# Security

This document states what this router defends against, what it does not, and
which weaknesses are accepted deliberately. The unflattering parts are the
useful ones.

## Threat model

**Assumed hostile.** The campus network. It is a shared segment with WEP, which
provides no meaningful confidentiality against anyone on it. Assume every byte
crossing `wlan0` is readable and modifiable by other users of that network.

**Assumed hostile.** The public internet, whenever remote access is enabled.
The console is reachable at a public hostname with no identity provider in
front of it; the administrator password is the only barrier.

**Trusted.** The LAN behind `eth0`, and physical access to the Pi. Anyone with
either can read the SD card and everything on it.

**Partly trusted.** The relay host, when remote access is enabled. It can deny
access and it can present its own certificate to a browser that clicks through
the warning — but the TLS session terminates on the router, so it cannot read
one, and the key it authorises can publish one loopback port and nothing else.
See [remote-access.md](remote-access.md).

**Out of scope.** A malicious tunnel server, a compromised distribution
package, and anyone who can already run code as root on the router.

## The privilege boundary

The console process is the most exposed component: it terminates TLS, parses
HTTP, and is reachable from the internet. It therefore holds nothing worth
stealing.

| | `routerd` | `routerweb` |
|---|---|---|
| Runs as | root | `pi-router-web` |
| Site configuration | yes | yes — it holds no secrets |
| Secrets file | yes | **no** |
| Database handle | yes | **no** |
| Encryption key | yes | **no** |
| Password verifier | yes | **no** |
| Captive passwords | yes | **no** |
| Can invoke commands | yes | **no** |

The console forwards a submitted password over the control socket and receives
only a verdict. A flaw in the HTTP or TLS stack therefore cannot leak the
material an attacker would need for an offline attack.

Authorisation uses `SO_PEERCRED`: the kernel's record of the connecting
process's uid, which nothing the client sends can influence. Methods are
classified, and `AccessPrivileged` methods — firmware, converge, restore — are
refused to any uid but 0. A completely compromised console cannot reach them.

The console can *ask about* two of those areas without being able to act on
them. `firmware.status` reports which managed files are installed and whether a
change is waiting to be confirmed; `backup.list` reports the names, sizes and
times of stored backups. Both are `AccessRead` and separate registrations — the
privileged methods are unchanged, so this widens what the console can see
without widening what it can do.

Neither reports contents. A backup cannot be downloaded through the console,
because that would move the database, captive passwords included, through the
process that deliberately holds no database handle. `internal/ipc` has a test
asserting both classifications, since the registry is the boundary.

## Issues found in the previous implementation

These were identified by reading the deployed code and are fixed here.

### Audit-log forgery through a trusted header

`web.py:80` accepted an authentication header as the actor whenever
`remote_addr` was `127.0.0.1` or `192.168.50.1`:

```python
email = request.headers.get("Cf-Access-Authenticated-User-Email", "").strip()
if request.remote_addr in {"127.0.0.1", "192.168.50.1"} and email:
    return email[:100]
```

The reverse relay forwards to `192.168.50.1:443`, so **every** request arriving
from the internet appeared to come from exactly that address. Any internet
client could set the header and write an arbitrary identity into the audit log.

Impact is limited to log integrity — the header granted no access — but a log
an attacker can write is not a log. Fixed by deriving the actor from the
authenticated session and always qualifying it with the socket peer's verified
identity, so a claimed name can never stand alone.

### Login throttling that locked out the operator

Throttling counted failures per source address and refused further attempts
past five in five minutes. Behind the relay every remote request shares one
source address, so five wrong guesses from anyone on the internet locked the
operator out of their own router — a brute-force defence that hands over a
denial of service.

Fixed by **delaying rather than refusing**, with separate per-source and global
budgets. A mistyped password costs nothing; a thousandth guess costs seconds.
The password itself is protected by argon2id, so the delay is defence in depth
rather than the only barrier.

### Plaintext credentials in circulated backups

Captive passwords were stored in plaintext. The live database is root-only, so
that is defensible on its own — but the nightly backups inherit it, and backups
get copied to workstations far more casually than live databases do.

Fixed by encrypting the password column with XChaCha20-Poly1305. The key lives
in `/etc/pi-router/secret.key` and is deliberately **not** part of a backup, so
a leaked backup is not a credential disclosure.

### A reverse forward that could not recover on its own

Not a vulnerability against an attacker — a self-inflicted denial of service,
which is the kind that actually happens. The relay host's `sshd` ran with the
default `ClientAliveInterval 0`, so a forward whose client vanished without
closing its socket kept holding the published port for as long as the kernel's
TCP keepalive took to notice: two hours, and longer behind a NAT. For that
whole window the router's reconnections were refused and the console was
unreachable from outside, with the only symptom a restart loop on the router
and nothing wrong there at all.

Found on the live deployment mid-failure, at restart 539. Fixed by the scoped
`ClientAliveInterval` policy the relay installer writes, which reaps the dead
session in about forty-five seconds. Recorded here rather than in operations
because availability of the management plane is a security property: it is the
route by which everything else gets fixed.

### `sudo` as the privilege mechanism

Replaced by the control socket, as described above.

### Weaker password hashing

scrypt with `n=16384, r=8, p=1` (≈16 MiB) → argon2id with 64 MiB and three
passes, which is roughly a fifth of a second on a Cortex-A72. Verification uses
the parameters each hash was created with, so tuning them later cannot lock the
operator out.

## Accepted weaknesses

### The captive portal login is plaintext HTTP

The gateway only serves a usable login endpoint over HTTP, so captive
credentials cross the campus segment unprotected. **Nothing this router does
can fix that.**

The response is to treat these credentials as low-value: they are rotated,
each is expected to be exhausted or revoked eventually, and the console never
displays them. They authorise campus internet access and nothing else. Do not
reuse them anywhere.

### The file browser at "/" is readable by anyone who finds the hostname

`fileserver2` is browsed with a single account the router holds, and needs no
credentials from the visitor. The console is reachable from the internet
through the Cloudflare tunnel. Therefore: **anything that account can read,
anyone who knows the hostname can read.**

This is intended, not overlooked. It is the reason the feature exists — the
share is meant to be reachable by people who are not on the campus network and
have no account of their own.

What follows from it, and what does not:

- The blast radius is exactly the rights of the account named in
  `fileserver.account`. Folders it cannot open stay closed and say so. Choosing
  a *less* privileged campus account is the single most effective control here,
  and costs nothing.
- Access is read-only in the code, not by configuration. There is no upload,
  rename, or delete path to be turned on by mistake.
- The host list is closed. No request anywhere names an address, so this is not
  a proxy into the rest of the campus network.
- `noindex, nofollow` keeps it out of search results. That is obscurity, and is
  counted as nothing.
- The daily budget and the concurrency caps bound what it *costs*, not who can
  reach it. They are not a security control and should not be read as one.

If the intent ever changes, the fix is `auth = "user"` on that host — every
visitor then supplies their own credentials — not a tightening of the limits.

### The VPS cache holds public chunks in plaintext

With `CACHE=enabled`, cloudflared forwards only the anchored
`^/api/browse/chunk/public$` path to a plaintext loopback listener. This is
acceptable only because those bytes are already public to anyone with a valid
short-lived capability and both processes are on one VPS. It is not acceptable
for private chunks: their route remains the current catch-all origin, and the
cache independently rejects capabilities not marked public.

The cache does not trust Cloudflare's routing decision. It verifies the
router-signed capability on hits and misses, follows no origin redirects, and
caches only a verified response explicitly labelled public with matching
digest, chunk, profile, and length. Misses cross the SSH reverse forward under
TLS verified with the same copied public CA and `ORIGIN_ADDR` server name.
Cloudflare edge caching is bypassed for this path so these checks cannot be
skipped by an edge object.

The service has a separate no-login account, cannot read `/etc/cloudflared` or
its tunnel token, can connect and bind only on loopback, has no capabilities or
swap, and writes only `/var/cache/pi-router-cache`. The 20 GB store has LRU
eviction and no TTL because objects are immutable; purge it when public access
is withdrawn or the trust decision changes.

### A visitor's own file-server credentials pass through this router

Browsing `fileserver` means typing a campus password into a page served by a
Raspberry Pi. That is a real trust ask, and the page says so in as many words.

The credential is proved against the file server, held in the console process's
memory keyed by the hash of a random cookie token, and forgotten on sign-out,
after 30 minutes idle, at 8 hours regardless, or when the process restarts. It
never reaches the database, the control socket, the event log, or any log line;
`smb.Credential` redacts under every formatting verb and a test enforces it.
`routerweb.service` sets `MemorySwapMax=0` so the pages holding it cannot reach
the Pi's swapfile.

What this does not defend against: anyone who can change the code running on
this router, or read its memory, can read those credentials. The console
process is the one most exposed to attack, and it is the one holding them.

### The campus uplink is WEP

WEP is broken. Traffic on that segment is readable by anyone nearby. This is
the reason the tunnel exists, and the reason DNS is redirected through it when
tunnelling is on — otherwise every name a client looks up leaks to the campus
resolver regardless of where its traffic goes.

### The console is exposed without an identity provider

Remote access is deliberately configured without an identity layer in front.
The mitigations are argon2id, delay-based throttling, server-side revocable
sessions, and optional TOTP.

**If this console is reachable from the internet, enable TOTP.** One password
is thin protection for a device that routes other people's traffic.

```toml
[web]
totp = true
```

### Client UDP is tunnelled, when `tunnel_udp` is set

This section previously stated that UDP transparent proxying "does not deliver
on this kernel", and that a wildcard-bound `IP_TRANSPARENT` listener received
nothing. That is wrong, and the record is worth keeping straight because the
conclusion cost the network every UDP application it had.

Measured on the router, with a socket bound to the router's *own* address —
not a wildcard — and a client sending to a foreign destination:

```
RECEIVED from 192.168.50.179:49270 -> original destination 8.8.8.8:12399
```

Three datagrams sent, three delivered, with the destination the client aimed
at intact in `IP_RECVORIGDSTADDR`, which is the part a transparent proxy
actually needs. What the original attempt was missing is not recorded. What
matters is that the wildcard bind it concluded was necessary is not — so the
proxy port stays bound to the LAN address and is never exposed to the uplink.

With `tunnel_udp` set, client UDP is tproxied to the same inbound as TCP and
leaves through the tunnel:

```
from 192.168.50.179:52287 accepted udp:104.29.138.187:19325 [tproxy-in -> tunnel]
```

That is a voice call being carried. Broadcast and multicast are returned before
interception: they are local by definition, and handing mDNS or SSDP to a
tunnel publishes the shape of the LAN for nothing.

A warning about verifying this, learned the hard way: the acceptance lines are
sparse, and a `journalctl --since -2min | grep tproxy-in` that happens to fall
between calls shows nothing at all. That reads exactly like a black hole and is
not one. Check the rule counter and a wide log window together before
concluding that UDP is not being carried.

Clearing `tunnel_udp` restores the previous behaviour — an explicit ICMP
port-unreachable, so applications fail fast and visibly rather than hanging.
That remains the right failure if UDP ever cannot be carried, and it is the
rollback if the path breaks: the health check is TCP over the SOCKS inbound, so
a broken UDP path is invisible to it and will never fail the router open.

### QUIC is a choice, not a limitation

`block_quic` rejects UDP/443 with an ICMP port-unreachable — measured at about
two milliseconds on this router, so browsers fall back to TCP immediately
rather than stalling.

It is no longer about capability. With `tunnel_udp` the proxy carries QUIC
perfectly well. The trade is that multiplexing is disabled on the outbound, so
each QUIC connection becomes its own stream to the tunnel server and a browser
opens many; blocking it spends one fallback round trip per connection instead.
When both settings are on, blocking wins — the QUIC rule is matched first, or
the setting would read as enabled and do nothing.

### Fail-open is a deliberate confidentiality trade

When the tunnel fails, client traffic falls back to the campus network in
clear. That is a real reduction in confidentiality, chosen because the
alternative — clients with no connectivity and no way to reach the console that
would fix it — is worse for this deployment. The console states the effective
mode prominently so the trade is never invisible.

If a deployment needs fail-*closed*, that is a genuine change to
`internal/health`, not a configuration flag, and it should be made deliberately.

### TLS uses a private certificate

The console serves a self-signed certificate by default. Install the CA on
admin devices and verify the fingerprint out of band on first use. Do not click
through a certificate warning to type an administrator password.

## Hardening in place

**Web layer.** `default-src 'none'` CSP with no `unsafe-inline` anywhere;
`SameSite=Strict` session cookies, `HttpOnly` and `Secure`; CSRF tokens plus
`Origin`/`Referer` validation on every mutating request; a 64 KiB body limit;
`nosniff`, `DENY` framing, `no-referrer`; no cache on anything derived from
router state.

**Sessions.** Server-side and revocable. The cookie carries a token; the
database stores only its SHA-256, so a leaked backup cannot be replayed as a
live session. Changing the password revokes every session, including the one
that changed it. Idle timeout applies independently of absolute lifetime.

**systemd.** Both units run under `ProtectSystem=strict` with explicit
`ReadWritePaths`, a bounded `CapabilityBoundingSet`, `SystemCallFilter`,
`MemoryDenyWriteExecute`, `RestrictNamespaces`, and `ProtectProc=invisible`.
The console additionally gets `NoNewPrivileges`, `PrivateDevices`, read-only
access to its own TLS material, and memory and task limits, because it is the
most likely thing here to be attacked.

**Data at rest.** Database, backups, and secrets are `0700`/`0600`, root-owned.
The console's account can traverse `/etc/pi-router` only far enough to read the
TLS key.

**Exports.** CSV export escapes leading `=`, `+`, `-`, `@` so an
operator-supplied username cannot become a formula executed by a spreadsheet.

## Reporting

Found something? Open an issue, or mail harsh@codelif.in. If it is exploitable
from outside the LAN, please say so privately first.
