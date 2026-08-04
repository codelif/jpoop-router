# The file browser

The router's hostname opens a read-only browser of a campus SMB share. The
operator's dashboard moved to `/admin` and still wants the administrator
password; everything at `/` answers to anyone.

```
https://router.jpoop.in/          the file browser, no login
https://192.168.50.1/             the same thing, from the LAN
https://router.jpoop.in/admin     the dashboard, administrator password
```

## What it is

Two hosts, fixed in configuration, offered in a dropdown:

| Host | Who it authenticates as |
|---|---|
| `fileserver2` | the router's own account, for everyone, no sign-in |
| `fileserver` | each visitor's own credentials, typed by them |

Both are read-only. There is no upload, rename, delete, or mkdir, and adding
one would be a change of kind rather than degree: the service reads with a
shared account that anyone can reach anonymously, so the only safe thing it can
do with that account is look.

Listings carry a name, a size, and a date modified. Directories report no size
— working one out means walking the directory, which over this uplink is
minutes of round trips for a number nobody asked for.

## What it is not

**It is not private.** `fileserver2` needs no credentials, and the router is
reachable from the internet through the Cloudflare tunnel. Anything the account
named in `fileserver.account` can read, anyone who knows the hostname can read.
That is the intended behaviour, and the limits below bound what it costs rather
than who can reach it. If that stops being the intent, the fix is
`auth = "user"` on that host, not a tweak to the limits.

**It is not a proxy.** Nothing anywhere accepts an address. The host list comes
from configuration and a request naming anything else is a 404. A file browser
that takes a hostname is an open door into everything the router can reach,
which here is the campus network.

**It does not mount anything.** `internal/smb` is a userspace SMB2 client.
Both systemd units block the mount syscalls outright, and shelling out to
`smbclient` would put a fork on the request path. Neither is needed.

## Credentials

### The router's account

`fileserver.account` names a credential in the store, *by username*. The daemon
decrypts it and hands it to the console over the control socket
(`fileserver.account`), which is the only secret that crosses that socket
outward. It is not the database key and not the administrator's verifier, and
the console cannot ask for any other: the method takes no parameters, and the
daemon supplies the username from its own configuration.

Because the browser now depends on that credential, **the daemon refuses to
archive or disable it** while it is named. The refusal says why. Rotating its
password is unaffected — that is how a rotation is supposed to work — and the
console re-fetches the account the next time the file server rejects it, so a
rotation does not need a restart.

### A visitor's own credentials

Typed into the sign-in dialog on `fileserver`, proved by opening an SMB session,
then held in the console process's memory keyed by the SHA-256 of a random
cookie token. 30 minutes idle, 8 hours hard ceiling, swept on a ticker.

They are never written to the database, never sent over the control socket,
never put in the event log, and never logged. `smb.Credential` implements
`String` and `GoString` so that a struct printed by accident still redacts, and
there is a test asserting no formatting verb spills it.

`routerweb.service` sets `MemorySwapMax=0`. That is the way the promise breaks
without anyone deciding to break it: a page evicted to the Pi's swapfile is a
password on a disk that outlives the process.

## Personal shares

A campus file server publishes one share per account, so `fileserver` answers
its share list with **9,308 names, of which 9,285 are an enrolment number**.
None of them is readable by anyone else — the server refuses them — but a list
of ten thousand strangers' folders is not a file browser, it is a directory of
who attends, and it costs half a megabyte to send on every visit.

So a host may declare which share names are personal:

```toml
personal_shares   = "^[0-9]+$"
personal_prefixes = ["99"]
```

A share matching the pattern is shown **only to the visitor who owns it** —
whose username equals the share name, or equals it minus one of the prefixes.
Everything that does not match is shown to everybody, unchanged. On this campus
that turns 9,308 rows into 24: the 23 real shares plus the visitor's own folder.

The match is on the whole name, never a prefix or a substring. `18101001` and
`24010302230` are both near misses that a looser rule would have shown to
`2401030223`, and showing someone a stranger's folder is exactly what this is
here to prevent.

Two things it is not. It is **presentation only** — the file server decides what
can actually be read, and refuses these whether or not they were listed. And it
needs `auth = "user"`, because a host everyone browses as one shared account has
no signed-in visitor to own anything; configuring it there is refused at load.

`fileserver2` sets neither, so its share list is untouched.

## Folders the account cannot read

The common case on a shared file server, and the one worth getting right. A
listing says what is in a directory, not what can be opened, so there is no way
to know before trying.

`STATUS_ACCESS_DENIED` becomes a `denied` code, a 403, and a message naming the
account that was refused — a visitor browsing anonymously has no other way to
learn which account the router used for them. The interface marks the row with
a lock and **keeps it marked for the rest of the visit**, rather than showing a
toast that scrolls away while they are still working out what happened. The
fact is not transient: the folder will still be closed on the next click.

The full mapping is in `internal/smb/errors.go`. The distinctions that matter:

| What happened | Code | What the page does |
|---|---|---|
| No rights to this folder | `denied` | locks the row, steps back out |
| Credentials rejected | `auth_failed` | reopens the sign-in dialog |
| No such share | `no_such_share` | message |
| Host not answering | `unreachable` | message |

## What it costs

Every byte matters differently depending on where it goes.

- **From the LAN**, nothing. The router reads from a campus file server and
  writes to a campus client; both legs stay inside the campus and the uplink is
  never touched.
- **Through the relay**, twice. The router pulls the file in over the metered
  wireless link and pushes every byte back out over it. This is the most
  expensive thing the router does.

So `fileserver.limits.daily_budget` counts only the relayed path, and refusing a
LAN download would protect a quota nobody is spending.

The two are told apart **by source address**, never by `Host` or a forwarding
header: the budget is the only thing between an open file browser and a month's
allowance, and must not be steerable by a client. The rule is not simply
"outside `downstream.cidr`", though. The relay's forward is opened outward by
the router, so its ssh client receives the forwarded channel and dials the
console from the router itself — every request from the internet arrives from
`192.168.50.1`. A plain prefix check reads that as "on the LAN", which means
the budget can never bind on the only traffic it exists to bound. The router's
own address therefore counts as relayed, and no genuine LAN client can hold it.

The dashboard's Usage view shows both columns side by side.

### Everything done to make it cheaper

| Measure | Effect |
|---|---|
| Split bundles | `/` is ~50 kB over the wire; the dashboard's charts, event stream, and command palette are reachable only from `/admin` |
| Precompressed assets | `.br` and `.gz` written at build time, ~3.5× on JS and CSS, no CPU per request |
| `ETag` + 304 | revalidating a listing costs a header round trip instead of a body |
| Listing cache | 10 s server-side, so clicking into a folder and back is free |
| Session pool | an SMB session is four round trips to set up; it is reused across requests |
| `Range` support | an interrupted 350 MB download resumes instead of restarting |
| Client-side sort and filter | reordering rows never re-asks the router |
| Pagination | one pathological directory cannot become a multi-megabyte response |
| No thumbnails or previews | nothing is fetched that was not asked for |

### Limits

```toml
[fileserver.limits]
daily_budget             = "20GB"  # relayed path only; 0 disables
max_concurrent           = 8       # downloads in flight, everyone
per_source_downloads     = 3       # downloads in flight, one address
list_requests_per_minute = 120     # per source; delays, never refuses
list_cache_ttl           = "10s"
session_idle             = "30m"
session_max              = "8h"
```

Listing pressure is answered with **delay, not refusal**, for the same reason
the login limiter is: every relayed request shares one source address, so a
refusal threshold hands one visitor a denial of service against everyone
arriving the same way.

`per_source_downloads` is deliberately not the primary defence, for the same
reason. It stops one LAN client with a download manager from taking every slot;
`max_concurrent` is what bounds the rest.

## Configuration

See `[fileserver]` in `deploy/site.example.toml` for the annotated form. The one
thing that catches people:

> **`address` must resolve from the router.** A bare NetBIOS name will not. The
> router asks the tunnel's resolver, with campus DNS only as a fallback, and
> neither speaks NetBIOS. Use an IP address, or a name campus DNS answers for.

If both file servers sit in `172.16.0.0/12` they already bypass the tunnel —
`DefaultBypass` covers that range — so SMB goes out `wlan0` directly and does
not consume tunnel capacity.

## Developing on it

```bash
make dev     # https://127.0.0.1:8443
```

`scripts/dev.sh` sets `driver = "memory"`, which serves a fixed tree with no
network at all — the same affordance `captive.driver = "none"` provides for the
portal. It includes the things that are otherwise awkward to arrange on purpose
and impossible to arrange off-campus:

- `Coursework/Faculty-only` always denies, so the lock treatment is reachable
- a 356 MB file and a 1 GB file, for exercising ranges and resumption
- the `fileserver` host accepts any username with the password `devpassword`,
  so both sides of the credential path can be walked

## Where things live

| Path | What |
|---|---|
| `internal/smb/` | the SMB client, path canonicalisation, error mapping, dev backend |
| `web/browse.go` | the endpoints |
| `web/browse_session.go` | visitors' credentials, in memory |
| `web/browse_limits.go` | listing cache, rate limit, concurrency |
| `web/browse_usage.go` | accounting and the daily budget |
| `web/ui/src/browse/` | the page |
| `internal/config/fileserver.go` | the `[fileserver]` block |

Path canonicalisation is the only traversal defence, and it has to be: the SMB
client normalises `/` to `\` without ever resolving `..`, so anything that
survives `ParsePath` is sent to the server as written. It refuses rather than
resolves — there is no legitimate reason for a browser to ask for `..`, because
the page computes parent paths itself.
