# Remote access

The router is behind a captive portal on a network it does not control. It has
no public address, no inbound port, and no prospect of either. So the
connection is made outward: the router opens one restricted SSH session to a
relay host and publishes its console on that host's loopback, where a tunnel
connector serves it to the internet.

Two halves, described in one place. The router's half is `[remote]` in
`site.toml`, applied by `routerctl converge`. The relay host's half is
[`deploy/vps`](../deploy/vps), applied by its installer, which reads the same
values from `relay.env`.

## The path a request takes

```
browser
  │  https://router.example.net
  ▼
Cloudflare edge
  │  tunnel
  ▼
cloudflared on the relay host
  │  dials https://192.168.50.1:443 — an address that is not on this host
  ▼
nftables nat output, scoped to cloudflared's uid
  │  dnat to 127.0.0.1:24443
  ▼
sshd, holding the reverse forward
  │
  ▼ ─────────────── the forward, opened outward by the router ───────────────
routerweb on the router, 192.168.50.1:443
```

Each hop is somewhere a failure can hide, and each one is a line in
`deploy/vps/status.sh` in this order, so the first failing check is the first
thing that is wrong.

### Exact cache split

When the VPS cache is enabled, Cloudflare has one route above that path:

```text
^/api/browse/chunk/public$  -> http://127.0.0.1:24444
everything else            -> the current catch-all HTTPS origin
```

The expression is anchored deliberately. Query parameters carry the chunk
identity and capability but do not change the matched path. The manifest,
`/api/browse/chunk-key`, private chunks, and all console requests stay on the
catch-all. The cache obtains the signing key and cache misses through verified
TLS on the reverse forward; its fixed miss endpoint is
`https://127.0.0.1:24443/api/browse/chunk/origin`, with `ORIGIN_ADDR` as SNI.
Set Cloudflare edge cache eligibility to **Bypass cache** for the exact public
path, so capability enforcement and LRU ownership remain on the VPS.

## Configuring the router

```toml
[remote]
mode     = "ssh-relay"
hostname = "router.example.net"     # what the console is reached at

[remote.relay]
host        = "203.0.113.10"        # the relay host
user        = "pi-router-relay"     # the account there
remote_port = 24443                 # the port published on its loopback
run_as      = "pi-router-relay"     # the account here that holds the key
identity    = "/etc/pi-router/relay_ed25519"
known_hosts = "/etc/pi-router/relay_known_hosts"
```

`routerctl converge` renders `pi-router-relay.service` from this. What it
forwards *to* is derived rather than configured: the console's listener on the
downstream address, which is also the address the console's certificate is
issued for. Deriving both from one place is what stops the certificate and the
forward from disagreeing — a mismatch that shows up as a TLS error on the
relay host with nothing wrong on the router at all. Set `target` only if TLS
terminates somewhere else.

### Key material

Generate a key for the forward and authorise it on the relay host:

```bash
# On the router
sudo ssh-keygen -t ed25519 -N '' -C pi-router-relay \
    -f /etc/pi-router/relay_ed25519
sudo chown root:pi-router-relay /etc/pi-router/relay_ed25519
sudo chmod 640 /etc/pi-router/relay_ed25519

# Pin the relay host's own key, so the forward cannot be redirected
ssh-keyscan -t ed25519 203.0.113.10 | sudo tee /etc/pi-router/relay_known_hosts
```

`StrictHostKeyChecking=yes` with a pinned known-hosts file is what makes the
forward safe to run unattended. Without it the router either trusts whatever
answers on that address or refuses to connect at all, and the first is worse
than it looks: the session carries no secrets, but it does hand whoever
answers a live TLS connection to the console's front door.

Then on the relay host, put the public half in `relay.env` as `RELAY_PUBKEY`
and run the installer. It applies the restrictions itself:

```
restrict,port-forwarding,permitlisten="127.0.0.1:24443" ssh-ed25519 AAAA…
```

`restrict` removes every capability, `port-forwarding` adds one back, and
`permitlisten` narrows that one to a single loopback port. The key cannot open
a shell, run a command, forward an agent, or reach any other address from the
relay host.

## Why the forward is not enough on its own

### A dead session holds the port

This is the failure worth knowing about, because everything about it points at
the wrong machine.

`sshd` ships with `ClientAliveInterval 0`: it never probes an idle session. If
the router's uplink disappears without closing its socket — a roaming access
point, a NAT rebind, a power cut, all routine on a campus network — the
session on the relay host stays open, and it keeps holding the forwarded port.

Every reconnection the router attempts is then refused. The port it needs is
still held by its own dead session. With `ExitOnForwardFailure=yes` the new
`ssh` exits immediately, systemd restarts it, and it is refused again, for as
long as the kernel's TCP keepalive takes to notice the peer is gone — two
hours by default, and longer if a NAT is answering on the router's behalf.

From the router it looks like this:

```
pi-router-relay.service: Scheduled restart job, restart counter is at 539.
ssh[11669]: Error: remote port forwarding failed for listen port 24443
```

Five hundred restarts, no explanation, and nothing wrong on the router. From
the relay host it looks like an idle sshd. From the connector it looks like

```
error="Unable to reach the origin service … TLS handshake timeout"
```

The fix is on the relay host, in the sshd drop-in the installer writes:

```
Match User pi-router-relay
    ClientAliveInterval 15
    ClientAliveCountMax 3
```

Encrypted keepalives every fifteen seconds, three strikes, and the session is
reaped in about forty-five. The router's next retry succeeds.

The router's side helps only in that it stays out of the way: `RestartSec=15s`
so a survivable outage does not fill the journal, and no start rate limit at
all, because a limit here means a long enough outage leaves the console
permanently unreachable — the one thing remote access exists to prevent.

`ClientAliveInterval` is set inside a `Match` block, not globally. On a shared
host, a keepalive policy that reaps other people's sessions is not ours to
set.

A session that predates the policy keeps the old, effectively infinite,
timeout — so installing the fix does not by itself clear one that is already
stranded. The installer therefore checks, and it checks by making a request
through the port rather than by looking at the socket, because a stranded
session and a working one are indistinguishable from the outside. If nothing
answers, it closes the session; and it will only close one belonging to an
account the deployment authorises.

### The address the connector dials does not exist

The connector's ingress rule points at `https://192.168.50.1`, the router's
LAN address, because that is what the console's certificate is issued for. On
the relay host that address routes nowhere. A rule in the nat output hook,
scoped to the connector's uid, redirects its packets for that address to
`127.0.0.1:24443`:

```
table ip pi_router_relay {
	chain output {
		type nat hook output priority dstnat; policy accept;
		meta skuid cloudflared ip daddr 192.168.50.1 tcp dport 443 \
			dnat to 127.0.0.1:24443
	}
}
```

Scoped to one uid, so nothing else on that host can be redirected by it, and
in its own table, so removing it removes exactly this.

The alternative — an ingress rule pointing straight at `127.0.0.1:24443` with
`originServerName` set to the router's address — needs no redirect at all. It
is a reasonable choice; it moves a value the installer can check into a
dashboard field it cannot. `CONNECTOR=none` installs the forward and nothing
else, for a host where something already terminates public traffic.

## What this exposes

The console, on the internet, with the administrator password as the only
barrier. That is stated plainly in [security.md](security.md), along with what
mitigates it. The short version: **enable TOTP** if the console is reachable
this way.

```toml
[web]
totp = true
```

The relay host itself is exposed to rather less. The forward is inbound to a
loopback port on that host and outbound from the router; it carries TLS the
relay host cannot read, terminating on the router. A compromised relay host
can deny access, and can present its own certificate to a browser that ignores
the warning — but it cannot read a session, and it has no route into the LAN
beyond the one port it already reaches.

The optional cache changes that trust boundary only for public file chunks.
Cloudflared speaks plaintext to a loopback-only listener, while cache misses
still use the copied CA and verified router TLS. The cache account cannot read
the tunnel token, has no capabilities or swap, and can write only its private
cache directory. It rejects private capabilities even if Cloudflare is
misrouted to it.

## Checking it

On the relay host:

```bash
sudo ./status.sh
```

On the router:

```bash
routerctl status                      # shows the relay unit's state
systemctl status pi-router-relay
journalctl -u pi-router-relay -n 20
```

`remote port forwarding failed for listen port` means the port is held on the
relay host — see above. `Permission denied (publickey)` means the key is not
authorised, or `permitlisten` names a different port than `remote_port` does.
`Host key verification failed` means the relay host's key changed, which is
either a rebuild or something worth investigating before you replace the
pinned entry.
