# The relay host

The router sits behind a captive portal on a network it does not control. It
has no public address and no inbound port, and it never will. Remote access
therefore runs the other way round: the router opens one restricted SSH
session outward and publishes its console on a relay host's loopback, where a
tunnel connector picks it up.

This directory is that relay host's half. One installer, driven by values that
must agree with `[remote.relay]` in the router's `site.toml`. It can also run a
loopback-only cache for public file-browser chunks; existing configurations
remain relay-only because an omitted `CACHE` means `none`.

```
        internet ── Cloudflare edge
                          │
        ┌─────────────────┴──────────────────────────┐
        │ relay host                                 │
        │                                            │
        │   cloudflared ──► https://192.168.50.1:443 │
        │        │              (an address that     │
        │        │               is not here)        │
        │        ▼                                   │
        │   nftables nat output, scoped to its uid   │
        │        │                                   │
        │        ▼                                   │
        │   127.0.0.1:24443 ── sshd ──────────────┐  │
        │   127.0.0.1:24444 ◄── routercache       │  │
        │          │ miss: verified TLS to :24443 │  │
        └─────────────────────────────────────────┼──┘
                                                  │  reverse forward,
                                                  │  opened by the router
        ┌─────────────────────────────────────────┼──┐
        │ router                        routerweb ┘  │
        └────────────────────────────────────────────┘
```

## Install

```bash
cp relay.example.env relay.env
$EDITOR relay.env
# If CACHE=enabled, build routercache for the VPS and stage it at CACHE_BINARY.
# Set CACHE_BINARY_SHA256 to the digest produced by the trusted build.
sudo ./install.sh relay.env
sudo ./status.sh relay.env
```

Then on the router, set `[remote]` in `site.toml` to match and run
`sudo routerctl converge`, which writes the forward's unit.

The installer is idempotent and reports what it changed. It is safe on a host
running other services: every file it writes is its own, its firewall rule
lives in a table of its own, and the one piece of shared configuration it
touches — sshd — is a scoped drop-in validated with `sshd -t` before anything
is reloaded, with the previous file kept beside it.

## Why the redirect exists

The connector's ingress rule points at `https://192.168.50.1`, the router's
LAN address. That address does not exist on the relay host, and it is not
supposed to: it is the name the console's certificate is issued for, so
pointing the connector anywhere else means either a certificate mismatch or
turning certificate verification off. An `nft` rule in the nat output hook,
scoped to the connector's uid, sends its packets for that address into the
forward instead.

The alternative is an ingress rule pointing at `https://127.0.0.1:24443` with
`originServerName` set to the router's address, which needs no redirect at
all. It is a fine choice — it just moves a value this installer can verify
into a dashboard field it cannot. Set `CONNECTOR=none` if you prefer it.

## Public chunk cache

The request split is exact. In the Cloudflare Tunnel public-hostname routes,
add this rule immediately above the existing catch-all and leave that catch-all
unchanged:

| Field | Value |
|---|---|
| Hostname | `CACHE_PUBLIC_HOSTNAME`, or the current console hostname when empty |
| Path | `^/api/browse/chunk/public$` |
| Service | `http://127.0.0.1:24444` (or `CACHE_PORT`) |

Also add a Cloudflare Cache Rule that sets cache eligibility to **Bypass cache**
for that exact path. Cloudflare is transport only; `routercache` is the one
cache and revalidates every signed capability. The manifest, chunk signing key,
private chunks, `/admin`, and every other request continue through the existing
catch-all HTTPS origin. On a miss, the cache uses
`https://127.0.0.1:24443/api/browse/chunk/origin` with the copied router CA and
`ORIGIN_ADDR` as verified TLS server name.

The Cloudflare-to-cache hop is plaintext only because both ends are on the same
host and systemd restricts the service to loopback. Only chunks explicitly
marked public can enter it; private visitor-authenticated chunks never do. The
default capacity is 20,000,000,000 bytes. Objects are content-addressed and
evicted least-recently-used; they have no TTL. An expired capability cannot be
replayed, but an immutable object can remain until LRU eviction or purge.

Run `status.sh` before adding the route. The installer restarts only the cache
when cache inputs differ, checks both health endpoints, and restores the
immediately previous binary, config, CA, and unit if restart or verification
fails. A repeated install with identical inputs does not restart it.

## Why the ssh policy exists

`sshd` ships with `ClientAliveInterval 0`, meaning it never probes an idle
session. When the router's uplink disappears without closing its TCP socket —
a roaming access point, a NAT rebind, a power cut — the session stays open on
the relay host and keeps holding the forwarded port. Every reconnection the
router attempts is then refused, because the port it needs is still held by
its own dead session, and the console stays unreachable until the kernel's TCP
keepalive gives up, two hours later by default.

Seen from the router this is a service restarting every few seconds, hundreds
of times, with `remote port forwarding failed for listen port 24443` and
nothing else wrong anywhere. Seen from the relay host it is an idle sshd.

`ClientAliveInterval 15` with `ClientAliveCountMax 3` reaps it in about
forty-five seconds. The router's `RestartSec=15s` then reconnects on its next
attempt.

## Two things the drop-in gets right that are easy to get wrong

**It closes its `Match` block.** Ubuntu puts `Include sshd_config.d/*.conf` at
the *top* of `sshd_config`, so a drop-in that ends inside a `Match` makes
every global setting below it conditional on this one account — including
`Subsystem`, which is not permitted inside a `Match` at all, so sshd refuses
to start. The file ends with `Match all`.

**`RELAY_LEGACY_USERS` gets the keepalive and nothing else.** Those are
ordinary login accounts that a previous deployment happened to use for the
forward. Giving them the relay account's policy would repoint their
`AuthorizedKeysFile` at the relay's single restricted key and refuse them a
terminal — locking real people out of a host to tidy up a migration. They get
`ClientAliveInterval` alone, which only ever disconnects a client that has
stopped answering.

## Reclaiming a stranded forward

Whether the port is held tells you nothing: a session whose client vanished
holds it exactly as a working one does, and its TCP connection stays
`ESTABLISHED` because the kernel has not noticed yet. So the installer asks
the question that matters — it makes a request through the port. If nothing
answers, the forward is stranded, and it closes the session, but only when
that session belongs to an account this deployment authorises.

## What the key can do

```
restrict,port-forwarding,permitlisten="127.0.0.1:24443" ssh-ed25519 AAAA…
```

`restrict` removes everything and `port-forwarding` adds back only forwarding;
`permitlisten` then limits that to one loopback port. The key cannot open a
shell, run a command, forward an agent, or reach any other address from this
host. The sshd drop-in states the same limits a second time, independently,
because a restriction that exists in one place is a restriction one edit can
remove.

Keys live in `/etc/ssh/pi-router-relay.keys`, root-owned, outside the
account's home — so the account has no writable directory anywhere and cannot
add a key to itself.

## Files

| Path | What |
|---|---|
| `/etc/ssh/sshd_config.d/50-pi-router-relay.conf` | the scoped ssh policy |
| `/etc/ssh/pi-router-relay.keys` | the router's authorised key |
| `/etc/pi-router-relay/origin-relay.nft` | the redirect |
| `/etc/systemd/system/pi-router-origin-relay.service` | applies it at boot |
| `/etc/systemd/system/cloudflared.service` | the connector |
| `/etc/cloudflared/tunnel-token` | the tunnel's credential, `0640` |
| `/etc/cloudflared/router-ca.crt` | the router's CA, so the origin is verified |
| `/usr/local/lib/pi-router-cache/routercache` | staged cache binary, `0755 root:root` |
| `/etc/pi-router-cache/cache.toml` | generated fixed cache configuration |
| `/etc/pi-router-cache/origin-ca.crt` | the same public router CA |
| `/etc/systemd/system/pi-router-cache.service` | hardened cache unit |
| `/var/cache/pi-router-cache` | private 20 GB LRU storage |

Anything the installer displaced is kept alongside it as `.pi-router-orig`.

## Removing it

```bash
# First remove ^/api/browse/chunk/public$ from Cloudflare. The catch-all stays.
sudo CACHE_PATH_RULE_REMOVED=1 ./uninstall.sh relay.env
sudo CACHE_PATH_RULE_REMOVED=1 PURGE=1 ./uninstall.sh relay.env
```

Without `PURGE=1`, uninstall preserves cache objects and accounts. Purge removes
the cache storage and an installer-created cache account, but never a
preexisting cache account. The acknowledgement is deliberately mandatory when
cache files are present: removing the Cloudflare path rule must happen before
the local cache is stopped.

Stop `pi-router-relay.service` on the router too, or set `remote.mode = "none"`
there — otherwise it goes on retrying a forward that nothing will accept.
