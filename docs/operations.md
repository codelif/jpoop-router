# Operations

## First install

On a fresh Raspberry Pi OS with NetworkManager already managing the interfaces:

```bash
# On the workstation
cp deploy/site.example.toml site.toml
$EDITOR site.toml                  # uplink, subnet, portal, tunnel, remote access

cat > secrets.toml <<'EOF'
[uplink]
"ap-5g".key = "…"
"ap-2g".key = "…"

[xray]
uuid = "…"
EOF
chmod 600 secrets.toml

make deb
make deploy PI=pi                  # installs and verifies
make converge PI=pi                # applies site.toml to the system
```

Then sign in. The initial password is generated on first start and written to
the journal, once:

```bash
ssh pi 'sudo journalctl -u routerd | grep "initial administrator password"'
```

Change it immediately — the console's **Control** page, or `sudo routerctl passwd`.

## Everyday commands

```bash
routerctl status              # one screen: uplink, egress, clients, services
routerctl diag [--hours N]    # link quality, outages, probes, ping relay, shaping
routerctl events -n 50        # recent health and audit events
routerctl clients             # devices, live rates, today's traffic
routerctl scan                # visible access points

sudo routerctl health         # force a health cycle now
sudo routerctl login          # force a captive portal login
sudo routerctl egress direct  # steer new flows directly
sudo routerctl egress tunnelled

sudo routerctl converge --dry-run   # what has drifted from site.toml
sudo routerctl check                # validate configuration and secrets
```

From the workstation: `make status`, `make logs`, `make converge-check`.

The relay host, if remote access or the ping relay is enabled, has its own targets:

```bash
make vps-install VPS=relay                         # apply deploy/vps/relay.env there
make vps-status  VPS=relay                         # check the whole path, hop by hop
make vps-pingrelay VPS=relay VPS_GOARCH=arm64      # install the ICMP echo helper on the VPS
```

### Rolling out the VPS cache

Keep the current Cloudflare catch-all origin in place throughout:

1. Build `cmd/routercache` for the VPS architecture, copy it to the path in
   `CACHE_BINARY`, and set `CACHE_BINARY_SHA256` from the trusted build output.
2. Set `CACHE=enabled`, the dedicated user/port/capacity, and optional public
   hostname in `deploy/vps/relay.env`.
3. Run `sudo deploy/vps/install.sh deploy/vps/relay.env`. It validates the
   checksum, architecture where `readelf` is available, and generated config
   before replacement.
4. Run `sudo deploy/vps/status.sh deploy/vps/relay.env`. Do not route traffic
   until binary, unit, listener, `/healthz`, and `/readyz` all pass.
5. In Cloudflare Tunnel, add `^/api/browse/chunk/public$` to
   `http://127.0.0.1:24444` immediately above the unchanged catch-all. Add an
   exact-path Cache Rule with cache eligibility **Bypass cache**.

Only that public chunk path becomes plaintext on VPS loopback. Every other
request follows the existing origin. The local store is a decimal 20 GB LRU
with no TTL; capability checks still occur on every hit.

Rollback reverses rollout order. Remove the Cloudflare exact-path rule first,
confirm the catch-all serves requests, then stop or uninstall the cache. The
installer itself keeps the previous cache binary/config/CA/unit in a transaction
and restores it automatically if restart, health, or readiness fails.

```bash
# Preserve cached objects and accounts.
sudo CACHE_PATH_RULE_REMOVED=1 deploy/vps/uninstall.sh deploy/vps/relay.env

# Also delete cache storage and installer-created accounts/connector material.
sudo CACHE_PATH_RULE_REMOVED=1 PURGE=1 \
    deploy/vps/uninstall.sh deploy/vps/relay.env
```

`status.sh` reports object/byte occupancy from `index.json` when `jq` is
installed. For hit/miss accounting over an interval, compare successful
Cloudflare requests for the exact public path with router relayed origin chunk
counts: origin chunks are fills/misses and the remainder are hits. Coalesced
simultaneous requests share one fill, so retain request and fill totals.

## Deploying an update

```bash
make deploy PI=pi
```

This builds, installs, and then **verifies**: it waits for both services to be
active and for the console's health endpoint to answer. If verification fails
it prints the journal and reinstalls the previous package automatically.

Deploy deliberately does not converge or touch firmware. Both can disconnect
the router, and a deploy should be boring and repeatable. If configuration has
drifted, deploy says so and leaves it to you.

To go back manually:

```bash
make rollback PI=pi
```

Every package ever deployed is cached on the router under
`/var/cache/pi-router-deploy`, so a rollback works from any machine.

---

## When something is wrong

### The console will not load

```bash
ssh pi
systemctl status routerweb routerd
journalctl -u routerweb -n 50
```

`routerweb` waits up to 60 seconds for the daemon at startup rather than
exiting, so a console that is down usually means the daemon is down.

### Clients have no internet

Check what the router thinks first:

```bash
sudo routerctl status
```

- `captive: offline` → the portal session lapsed and login is failing. Check
  `routerctl events` for the portal's own message; usually every credential is
  out of quota.
- `egress: xray requested, native effective` → the tunnel failed and the router
  failed open. Clients should still work; the tunnel is the problem.
- Both fine but clients still stuck → check interception matches the mode:

```bash
sudo nft list table ip pi_router
```

The fastest way out of a bad routing state is to stop steering new flows into
the tunnel:

```bash
sudo routerctl egress direct
```

Steering flips a single element in the `tunnel_on` nftables set rather than
reloading the table. Flows already established stay pinned to their original
path via conntrack marks (`0x2` tunnel, `0x4` direct), while new flows go
direct immediately. When the tunnel recovers, new flows return to it without
tearing down active direct TCP sessions; direct UDP flows move back to the
tunnel on the next datagram because campus drops direct UDP.

### Checking link quality and hiccups

Use `routerctl diag` (default 24 hours, or `--hours N`) to inspect recent
smoothness and outages, or open the **Link quality** card on the console's
**Uplink** page (backed by `GET /api/diag`):

```bash
sudo routerctl diag --hours 6
```

It prints current uplink, radio, steering, ping relay, and shaping/autorate
state followed by gateway ping loss and RTT, signal averages, radio retries and
beacon loss, recorded `uplink`/`captive`/`tunnel` outages, probe latency
percentiles (p50/p95/max), link events, non-clean probes, and recent
`wpa_supplicant`/`NetworkManager` disconnect lines with 802.11 reason codes.

### Name resolution is slow

`tuning.dns_cache` points the interception rules at the resolver
NetworkManager already runs, instead of past it to the tunnel's own forwarder.
Ask for the same name twice and compare:

```bash
for i in 1 2 3; do dig +tries=1 @192.168.50.1 www.wikipedia.org A | grep "Query time"; done
```

The first may be tens of milliseconds. The rest should be 0 or 1 ms. If they
are not:

```bash
# Is the fragment there, and did the resolver restart to read it?
sudo cat /etc/NetworkManager/dnsmasq-shared.d/pi-router-cache.conf
sudo journalctl -u NetworkManager | grep -c "started, version"

# Does the redirect point at :53 rather than :1053?
sudo nft list chain ip pi_router dns_redirect
```

dnsmasq re-reads that directory only when it starts. `SIGHUP` clears its cache
and reloads host files but not its configuration, so a fragment delivered by
signal alone looks applied and is not; convergence restarts the process
instead, and NetworkManager respawns it in well under a second.

If clients can route but resolve nothing, the tunnel is down and
`tuning.dns_fallback` is empty — the cache has one upstream and it is closed.
Add resolvers this network can reach and converge.

### Bandwidth shaping, per-device speed caps, and autorate

To keep one busy client from spiking everyone else's latency and to cap
individual devices, configure `[shaping]` in `site.toml`:

```toml
[shaping]
download = "45mbit"
upload   = "40mbit"
autorate = true
```

Rates accept only tc bit spellings (`bit`, `kbit`, `mbit`, `gbit`). Run
`make converge` after enabling shaping so `tuning/modules` writes
`/etc/modules-load.d/pi-router.conf` and loads the required kernel modules
(`ifb`, `sch_htb`, `sch_cake`, `sch_fq_codel`, `cls_flower`, `cls_matchall`,
`act_mirred`); `routerd` runs with `ProtectKernelModules=true` and cannot load
them itself. Restart `routerd` if only `router.toml` changed.

Per-device download and upload caps (in Mbit/s, minimum 0.064 Mbit/s, empty to
lift) are set from the device sheet on the console's **Clients** page. Inspect
the live queues and autorate state with:

```bash
sudo routerctl diag | grep shaping
sudo /usr/sbin/tc -s class show dev eth0
sudo /usr/sbin/tc -s class show dev ifb-eth0
```

When `autorate = true`, `routerd` times a TCP handshake to `shaping.reflector`
(defaulting to the xray `server:port`) every second. If 2 of the last 3 probes
exceed the rolling baseline by more than 20 ms while a direction is over 50%
loaded, it cuts that direction's HTB ceiling to 90% of achieved throughput and
holds for 3 seconds, ramping back up when latency is clean. Because `SetTotals`
uses `tc class change`, autorate adjustments do not drop queued packets. If
`download` and `upload` are unset and no devices are capped, the shaper removes
its qdiscs and returns `eth0` to `mq`/`fq`.

To measure bufferbloat directly before tuning ceilings, run
`scripts/bufferbloat.sh pi`.

### Client pings do not work (ping relay)

Because the campus drops outbound ICMP and xray only carries TCP and UDP,
client `ping` relies on `[egress.xray].ping_relay` (for example
`"127.0.0.1:24445"`).

Install the hardened helper on the VPS with:

```bash
make vps-pingrelay VPS=relay VPS_GOARCH=arm64
```

Verify the path on the router:

```bash
sudo routerctl diag | grep "ping relay"
ip rule show pref 101
ip route show table 102
ip addr show dev pirelay0
```

`nftables` marks client ICMP echo requests with `0x8`; `ip rule` priority 101
sends marked packets to table 102 via TUN `pirelay0`, and `routerd` forwards
them over the xray SOCKS inbound to `pi-router-pingrelay` on the VPS loopback.
Note that the VPS helper refuses non-public destination addresses, so pings to
private or campus IPs time out when sent through the relay, and the VPS xray
config must permit reaching `127.0.0.1:24445` (ideally blocking the rest of
`127.0.0.0/8`).

### `ssh` to the router feels slow to get a prompt

Most of it is the interactive shell, not the network:

```bash
ssh pi 'time bash -c exit; time bash -lic exit'
```

Around 7 ms against 141 ms here — bash-completion, loaded on every interactive
login. That is the operator's own shell configuration and this package does
not touch it; trim `~/.bashrc` if it matters.

The rest is the handshake, once per connection. `make` and `scripts/deploy.sh`
already share one connection across all their commands.

### Every credential is exhausted

```bash
routerctl status
routerctl events -n 30
```

Add a new one in the console under **Credentials**, or re-enable one whose
quota has reset. At least one credential must stay enabled — the router
enforces this, because disabling the last one strands it with no way to
re-authenticate once the session lapses.

The active credential cannot be archived. Switch away from it first.

### The uplink is on the wrong band

```bash
routerctl scan
iw dev wlan0 link
```

Profile preference is `autoconnect-priority` in `site.toml`; higher wins.
After editing:

```bash
make converge PI=pi
ssh pi 'sudo nmcli connection up ap-5g'
```

If 5 GHz channels are missing entirely, this is the firmware issue — see
[firmware-in-5ghz.md](firmware-in-5ghz.md).

### The console is unreachable from outside, but fine on the LAN

```bash
systemctl status pi-router-relay
journalctl -u pi-router-relay -n 20
```

`remote port forwarding failed for listen port` restarting in a loop means the
relay host is still holding the port with a session that lost its client. On
the relay host:

```bash
sudo deploy/vps/status.sh
```

This is the failure [remote-access.md](remote-access.md) covers at length; the
permanent fix is the ssh keepalive policy the relay installer writes.

### A UDP application does not work through the tunnel

Check `tunnel_udp` in `[egress.xray]` first. Without it, every client datagram
except DNS is answered with an ICMP port-unreachable while tunnelling, so
applications fail fast rather than hanging — Discord reports "No Route", games
never connect. Setting it carries UDP through the tunnel instead; see
[security.md](security.md).

With it set, confirm the traffic is being intercepted and is reaching the
tunnel rather than going nowhere:

```bash
sudo nft list chain ip pi_router tproxy_prerouting   # the udp tproxy counter climbs
sudo journalctl -u xray -f | grep 'udp:'             # accepted udp:... [tproxy-in -> tunnel]
```

If the counter climbs but nothing is accepted, the ruleset and the tunnel
configuration disagree about UDP — both come from `tunnel_udp`, so a converge
that applied one and not the other is the thing to look for.

If a client needs UDP more than it needs the tunnel:

```bash
sudo routerctl egress direct
```

### The clock is wrong

A Raspberry Pi has no battery-backed clock, so every boot starts from whatever
systemd last recorded and stays wrong until something corrects it. On a network
that blocks outbound UDP/123 — which captive campus networks routinely do —
nothing ever does, and the router runs indefinitely hours out. That misfiles
traffic accounting, timestamps the event log wrongly, expires console sessions
at the wrong moment, and eventually breaks certificate validation.

```bash
timedatectl                       # "System clock synchronized" is the answer
timedatectl show-timesync --all   # which server, and whether it replied
```

With `time.mode = "tunnelled"`, NTP travels the one path this kind of network
does allow. The chain is worth knowing when it breaks:

```
timesyncd → 127.0.0.2:123 → nft dnat → 127.0.0.1:11123 → xray → tunnel → time.cloudflare.com:123
```

Each hop can be checked:

```bash
sudo nft list chain ip pi_router ntp_output      # counters should climb
sudo journalctl -u xray | grep ntp-in            # "accepted udp:...:123 [ntp-in-0 -> tunnel]"
sudo journalctl -u systemd-timesyncd -n 20
```

No counters means timesyncd is not sending: check the drop-in names addresses
and not `host:port`, because it reads a port suffix as part of a hostname and
then syncs with nothing at all, silently. Counters but no xray line means the
tunnel is down — the clock will catch up on its own once it returns.

If the tunnel is unavailable for a long time and the clock must be corrected
now, take it from any authenticated source:

```bash
sudo date -u -s "$(curl -sI https://api.ipify.org | sed -n 's/^[Dd]ate: //p')"
```

Use HTTPS, not HTTP: a plain `Date` header on a WEP segment is settable by
anyone nearby, and a clock an attacker controls is worse than one that is
merely wrong.

### Locked out of the console

From a shell on the router:

```bash
sudo routerctl passwd
```

This also revokes every existing session. If TOTP is enrolled and the
authenticator is lost, clear it by setting `totp = false` in `router.toml` and
restarting `routerd`.

### The daemon will not start

```bash
sudo routerctl check          # configuration and secrets
journalctl -u routerd -n 50
```

The daemon degrades rather than refusing to start where it can: missing
secrets, an unavailable systemd, or no wireless are all warnings, not fatal
errors — because refusing to start also removes the console an operator would
use to fix the problem. A hard failure means the configuration is invalid or
the database cannot be opened.

---

## Backups

A backup is written automatically before any credential change, and can be
taken by hand:

```bash
sudo routerctl backup
```

Backups go to `/var/backups/pi-router/database/`, keeping the newest fourteen.
They are produced with `VACUUM INTO`, so they are consistent while the daemon
keeps writing — unlike copying the file, which under WAL captures a database
missing its most recent commits.

**Captive passwords in a backup stay encrypted.** The key is in
`/etc/pi-router/secret.key` and is not part of the backup. That makes a leaked
backup harmless, and it also means a backup is useless without the key — so if
you are moving to new hardware, copy the key too.

To restore:

```bash
sudo systemctl stop routerd routerweb
sudo cp /var/backups/pi-router/database/router-<stamp>.db /var/lib/pi-router/router.db
sudo chmod 600 /var/lib/pi-router/router.db
sudo systemctl start routerd routerweb
```

---

## Migrating from the Python implementation

See [migration.md](migration.md). Briefly:

```bash
sudo systemctl stop pi-router-admin pi-router-health.timer
sudo mv /var/lib/pi-router/router.db /var/lib/pi-router/router-legacy.db
sudo routerctl migrate --dry-run /var/lib/pi-router/router-legacy.db
sudo routerctl migrate /var/lib/pi-router/router-legacy.db
```

Credential IDs are preserved, so usage history stays attributed to the right
accounts.

---

## Firmware

See [firmware-in-5ghz.md](firmware-in-5ghz.md). The short version:

```bash
sudo routerctl firmware status
sudo routerctl firmware apply     # verifies, backs up, diverts, arms rollback
sudo systemctl reboot
```

If the uplink does not come back within the confirmation window, the change
reverts itself and the router reboots into what was working. You do not need to
be watching.

---

## Where things live

| Path | Contents |
|---|---|
| `/etc/pi-router/router.toml` | site configuration (a dpkg conffile) |
| `/etc/pi-router/secrets.toml` | wireless keys, tunnel identifier — `0600` |
| `/etc/pi-router/secret.key` | database encryption key — `0600`, back this up |
| `/etc/pi-router/tls.{crt,key}` | console certificate |
| `/etc/pi-router/relay_ed25519` | reverse relay key — `0640 root:pi-router-relay` |
| `/etc/pi-router/relay_known_hosts` | the relay host's pinned key |
| `/etc/ssh/sshd_config.d/60-pi-router.conf` | keepalives on the router's own sshd |
| `/etc/sysctl.d/60-pi-router.conf` | rendered from `[tuning]` |
| `/etc/modules-load.d/pi-router.conf` | kernel modules for traffic shaping |
| `/etc/systemd/system/pi-router-tuning.service` | pins the CPU governor |
| `/etc/NetworkManager/dnsmasq-shared.d/pi-router-cache.conf` | the LAN resolver's cache |
| `/var/lib/pi-router/router.db` | credentials, usage, events, sessions |
| `/var/backups/pi-router/database/` | database backups |
| `/run/pi-router/control.sock` | the control socket |
| `/usr/lib/pi-router/` | the two daemons |
| `/usr/bin/routerctl` | the CLI |
| `/usr/share/pi-router/firmware/` | replacement firmware, if used |

## Logs

```bash
journalctl -u routerd -f            # health, captive, egress
journalctl -u routerweb -f          # HTTP and TLS
routerctl events -n 100             # the router's own audit log
```

The journal carries operational detail; the event log carries what changed and
who changed it. The event log is what the console shows and what backups keep.
