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

## Shares worth showing

Two different problems, two rules. Both are presentation only: the file server
decides what can actually be read and refuses these whether or not they were
listed. What they buy is a first screen worth reading.

### Featured shares — most of the list does not open

`fileserver2` publishes 218 shares. Five of them can be read by the account this
browser uses, and three of those hold anything:

| | |
|---|---|
| `Study Material` | every department's folder — the substantial one |
| `time table` | current and old timetables |
| `OBE` | course outcomes, by year and department |
| `NETLOGON` | empty |
| `SYSVOL` | group policy |

The other 213 are staff home folders, and every one of them refuses. So a
visitor's first screen was 218 rows of which 215 did nothing, and the three that
worked were buried among them. Worse, the names inside `Study Material` —
`Physics`, `Chemistry`, `Computer Science & IT` — appear at the top level *as
shares that cannot be opened*, so the useless copy was the one people found
first.

```toml
featured_shares = ["Study Material", "time table", "OBE"]
```

A host's root then answers with these, plus `more: true`, and the page offers
**Show every share on this server** — which re-requests with `all=1` and gets
the server's own list. Nothing becomes unreachable; the short list is a default,
never a boundary. That is the whole difference from `shares`, which *is* a
boundary, and the two cannot be set together because the boundary would make the
default unreachable.

The default costs **no share enumeration at all** — it is answered before a
session is acquired, like `shares` — so the common path paints without the
router having spoken to the file server.

### Personal shares — the list is a directory of who attends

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

Unlike `featured_shares`, this one needs `auth = "user"`: a host everyone
browses as one shared account has no signed-in visitor to own anything, so the
rule would hide every personal share from everybody. Configuring it there is
refused at load.

The two hosts use one rule each. `fileserver` hides personal shares and features
nothing; `fileserver2` features three and hides nothing.

## Folders the account cannot read

The common case on a shared file server, and the one worth getting right. A
listing says what is in a directory, not what can be opened, so there is no way
to know before trying.

`STATUS_ACCESS_DENIED` becomes a `denied` code, a 403, and a message.

**Whose account the message names depends on whose it is.** On `fileserver` the
visitor typed the credentials a moment ago, so naming them answers the obvious
question — denied to whom? — with something they already know. On `fileserver2`
the account is the router's own, the page has no login, and the hostname answers
to the internet: naming it there published a campus enrolment number belonging
to a real person to anyone who clicked a locked folder, which on that host is
213 of 218 shares. It now says only "the account this browser uses".

`Host.nameable` is the single place that decides this, and every message goes
through it. The share-mount path had its own copy of the account name and was
the one a locked *share* actually hit, so the rule being in one place rather
than at each call site is the point.

The interface does two things with a refusal, because a refusal is two things at
once. The **toast** is the announcement: it says what happened, in a sentence,
and gets out of the way. The **lock on the row** is the memory, and it stays for
the rest of the visit — the fact is not transient, the folder will still be
closed on the next click, and someone who has forgotten which one it was will
click it again.

What the page must *not* do is move. An earlier version navigated into the
folder, failed, and navigated back out, which spent a history entry and a second
request to land where it started and painted a warning for the one frame between
the two. **Navigation now commits only on success**: the request is made for a
folder the page has not moved to yet, and a refusal costs nothing but the toast.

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

### How a relayed download runs

A LAN download is a plain link: the browser asks for `/api/browse/file` and owns
the transfer, which is what makes an interrupted 350 MB lecture resumable and
keeps the router's memory flat.

A relayed download cannot be, because the bytes have to be checked and may come
from the VPS cache rather than the router. So the page fetches the file itself,
a megabyte at a time, verifies each chunk against the signed manifest, and holds
the pieces as Blobs — in the browser's blob store, which pages to disk, not in
the tab's heap. When the last one lands it assembles them and hands the browser
a single object URL to save. Two chunk requests are kept in flight, which is one
below `per_source_downloads`, so a visitor downloading one file can still start
another.

This is deliberately *not* done with a service worker streaming through a
virtual URL, which is the obvious design and does not work. An `<a download>`
click is not a navigation: Blink hands the URL to the download manager, which
consults no service worker at any scope, so the request left the browser, missed
every route, and saved the single-page shell under the file's name — a 13 MB
lecture arriving as 1.3 kB of HTML, reported as a completed download.

What this costs, and where the edges are:

- Nothing reaches disk until the file is complete, and the bytes exist twice for
  a moment. A download interrupted at 99% starts again.
- Files above 2 GB (`MAX_BUFFERED_BYTES` in `web/ui/src/browse/download-client.js`)
  fall back to the plain link, as does any failure along the way: the reader
  loses the progress bar, never the file.
- The progress figures in the tray are bytes fetched, so they lead what the
  browser will report by the time it takes to assemble the file.

### VPS public-chunk cache

Only `fileserver2` chunks are public-cache eligible. A download first obtains a
signed manifest from the normal router origin. Each public chunk request then
uses the exact `/api/browse/chunk/public` Cloudflare route; private
visitor-credential downloads continue to the catch-all and can never enter the
VPS cache. The cache verifies the signed capability on both hits and misses and
accepts a miss response only when the router explicitly marks it public.

The VPS stores at most 20,000,000,000 bytes and evicts least-recently-used
objects. There is no TTL: names include the file digest and encoding profile,
so changed files become different immutable objects. Capability expiry still
applies to every request. Old objects disappear under LRU pressure or with
`PURGE=1 deploy/vps/uninstall.sh`.

Origin accounting records only misses, because a hit does not reach the router.
For hit/miss accounting, filter Cloudflare HTTP request logs to the exact public
path for successful cache requests and compare that with the router's relayed
chunk count/bytes over the same interval. Successful origin chunks are fills;
the remainder are hits. Concurrent requests for one missing object are
coalesced into one fill, so report both requests and fills rather than treating
bandwidth saved as a raw request ratio. `deploy/vps/status.sh` reports current
object/byte occupancy from the on-disk index when `jq` is available; the cache
does not claim a persistent hit counter it does not have.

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
| Split bundles | the dashboard's charts, event stream, and command palette are reachable only from `/admin` and are not in `/`'s bundle |
| Per-entry font loading | `/` takes mono 400 and 600; weight 500 is only rendered by the dashboard's large tiles, and skipping it saves 15 kB on a first visit |
| Precompressed assets | `.br` and `.gz` written at build time, ~3.5× on JS and CSS, no CPU per request |
| Featured shares | a root that would be 218 rows and a share enumeration is three rows and no round trip |
| `ETag` + 304 | revalidating a listing costs a header round trip instead of a body |
| Listing cache | 10 s server-side, so clicking into a folder and back is free |
| Session pool | an SMB session is four round trips to set up; it is reused across requests |
| `Range` support | an interrupted 350 MB download resumes instead of restarting |
| VPS public cache | repeated public chunks avoid the metered router uplink; private chunks bypass it |
| Client-side sort and filter | reordering rows never re-asks the router |
| `content-visibility` on rows | a 2,000-entry directory paints in roughly constant time, with no virtualisation code to keep in step with sorting |
| Pagination | one pathological directory cannot become a multi-megabyte response |
| No thumbnails or previews | nothing is fetched that was not asked for |

What a first visit actually costs, brotli, measured after `make ui`:

| | bytes |
|---|---|
| entry JavaScript | 10.4 kB |
| shared chunk | 43.7 kB |
| stylesheets | 9.0 kB |
| **code total** | **63.2 kB** |
| IBM Plex Sans, latin | 65.5 kB |
| IBM Plex Mono, 400 and 600 | 30.3 kB |
| **fonts total** | **95.8 kB** |
| **first visit** | **159.0 kB** |

The fonts outweigh everything else, which is worth knowing before anyone
optimises the JavaScript again. Every later visit is the code alone,
revalidated; the fonts are cached immutably.

That total is below what the page cost before the toast system, the keyboard
map and the file-type icons were added: dropping the mono weight nothing on this
page renders paid for all of them.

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

- `Coursework/Faculty-only` always denies, so the toast and the lock are reachable
- eight top-level shares that all deny, so "show every share" has something to
  reveal and the cost of revealing it can be felt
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
| `web/ui/src/browse/keys.js` | the keyboard map, and when not to act on a key |
| `internal/config/fileserver.go` | the `[fileserver]` block |

The page keeps one list of rows, sorted and filtered in `Browse.svelte` and
handed to the listing already applied, because the keyboard's idea of "the row
below this one" has to be the same list the eye is reading and the cheapest way
to guarantee that is for there to be only one.

**The page stores nothing of its own.** No cookie beyond the session token a
visitor gets by signing in to `fileserver`, and nothing about what they looked
at. The single exception is `mode-watcher` keeping the light or dark choice in
`localStorage`, which is a preference the visitor set on purpose.

A list of recently visited folders was built and then removed. It was correct in
every respect the code could check, but it meant the page kept a record of where
somebody had been, and the sign-in dialog two clicks away promises that nothing
is written down. A promise that needs a footnote is worth less than the feature
the footnote was for.

Path canonicalisation is the only traversal defence, and it has to be: the SMB
client normalises `/` to `\` without ever resolving `..`, so anything that
survives `ParsePath` is sent to the server as written. It refuses rather than
resolves — there is no legitimate reason for a browser to ask for `..`, because
the page computes parent paths itself.
