# Migrating from the Python implementation

The previous implementation (`pi-router-admin`: `routerctl.py` plus a Flask
console) can be replaced in place. Usage history, credentials, and the event
log all carry over.

## What carries over

| Data | Carried | Note |
|---|---|---|
| Credentials | yes | **IDs preserved** |
| Passwords | yes | plaintext in, encrypted at rest out |
| Daily usage per credential | yes | byte-for-byte |
| Event log | yes | ordering preserved |
| Runtime values | yes | includes the WAN counter baseline |
| `vpn_mode` setting | yes | translated to `egress_mode` |
| Administrator password | **no** | scrypt → argon2id; set a new one |
| Sessions | no | everyone signs in again |

Credential IDs are preserved deliberately. Usage rows and events reference
them, and renumbering would either break those references or silently
reattribute months of traffic to the wrong account — which is exactly the
history the old schema went to some trouble to keep honest.

The runtime values matter more than they look: they carry the WAN counter
baseline. Without them the first sample after migration would treat the entire
lifetime counter as one interval's traffic and record a spurious multi-gigabyte
spike.

## Before you start

Take a backup of the old database and keep it somewhere off the router.

```bash
ssh pi 'sudo cp /var/lib/pi-router/router.db /root/router-legacy-backup.db'
```

## Procedure

### 1. Install the new package

Installing does not disturb the old stack: the new units bind a different
socket and, until you configure `web.listen`, a different port. The old
console keeps running.

```bash
make deb
make deploy PI=pi
```

### 2. Write the configuration

Translate the old deployment into `site.toml`. The mapping:

| Old | New |
|---|---|
| `GATEWAY` in `routerctl.py` | `captive.endpoint` |
| `PROBE_URL` | `captive.probe_url` |
| `EXPECTED_EGRESS` | `egress.expected_ip` |
| `WAN_INTERFACE` | `uplink.interface` |
| NetworkManager `upstream-*` profiles | `[[uplink.profile]]` entries |
| NetworkManager `downstream` profile | `[downstream]` |
| `/etc/xray/config.json` | `[egress.xray]` (rendered from configuration) |
| `pi-router-relay.service` | `[remote] mode = "ssh-relay"` — converge now renders the unit |

Wireless keys and the tunnel identifier go in `secrets.toml`, referenced by
name. Read them out of the old system:

```bash
ssh pi 'sudo nmcli --show-secrets connection show upstream-AP1207-5g | grep wep-key0'
ssh pi 'sudo grep -o "\"id\": *\"[^\"]*\"" /etc/xray/config.json'
```

Validate before going further:

```bash
ssh pi 'sudo routerctl check'
```

### 3. Stop the old stack

```bash
ssh pi 'sudo systemctl stop pi-router-admin pi-router-health.timer \
    pi-router-health pi-router-backup.timer pi-captive-login'
ssh pi 'sudo systemctl disable pi-router-admin pi-router-health.timer \
    pi-router-backup.timer pi-captive-login'
```

Leave `xray.service` running — the new implementation manages the same unit.

### 4. Migrate the database

The old and new implementations use the same default path, so move the old file
aside first. `routerctl` refuses to migrate a file onto itself.

```bash
ssh pi
sudo systemctl stop routerd routerweb
sudo mv /var/lib/pi-router/router.db /var/lib/pi-router/router-legacy.db
sudo rm -f /var/lib/pi-router/router.db-wal /var/lib/pi-router/router.db-shm

# Dry run first: this reports what it would import and writes nothing.
sudo routerctl migrate --dry-run /var/lib/pi-router/router-legacy.db

sudo routerctl migrate /var/lib/pi-router/router-legacy.db
sudo systemctl start routerd routerweb
```

The dry run reads the old database read-only and immutable, so it is safe to
run while the old service is still up.

Migration only runs into an empty database. If you need to redo it, remove the
new `router.db` and repeat.

### 5. Converge and verify

```bash
sudo routerctl converge --dry-run     # review
sudo routerctl converge
sudo routerctl status
```

Then check the console: credentials present with their history, usage totals
matching, events continuous across the cutover.

### 6. Move remote access across

The old stack ran the reverse forward as the `cloudflared` account with its
key under `/etc/cloudflared`, authenticating to the relay host as whatever
login account was handy. The new one runs it as `pi-router-relay` with the key
under `/etc/pi-router`, authenticating as a dedicated account there.

The key itself does not have to change — the relay host's installer authorises
the same public key against the new account — so this is a move, not a
reissue:

```bash
sudo install -m 0640 -o root -g pi-router-relay \
    /etc/cloudflared/relay_ed25519 /etc/pi-router/relay_ed25519
sudo install -m 0644 -o root -g root \
    /etc/cloudflared/known_hosts /etc/pi-router/relay_known_hosts
```

Set `user = "pi-router-relay"` in `[remote.relay]`, run `sudo routerctl
converge`, and the old unit can go:

```bash
sudo systemctl disable --now pi-router-relay.service   # the old one
sudo routerctl converge                                # writes the new one
```

Both units have the same name, so converge replaces the file in place; the
disable above is only needed if you want the forward down while you switch.
Once the router is off the old login account, drop it from
`RELAY_LEGACY_USERS` on the relay host and rerun its installer.

### 7. Set a password and sign in

The administrator password does not carry over — the hashes are not compatible,
and rehashing would require the plaintext, which is the point of a hash.

```bash
sudo routerctl passwd
```

### 8. Remove the old stack

Once you are satisfied, and not before:

```bash
ssh pi
sudo rm -rf /opt/pi-router-admin
sudo rm -f /usr/local/sbin/pi-routerctl
sudo rm -f /etc/sudoers.d/pi-router-admin        # no longer needed by anything
sudo rm -f /etc/systemd/system/pi-router-admin.service \
           /etc/systemd/system/pi-router-health.{service,timer} \
           /etc/systemd/system/pi-router-backup.{service,timer} \
           /etc/systemd/system/pi-captive-login.service
sudo systemctl daemon-reload
```

Keep `/var/lib/pi-router/router-legacy.db` until you are confident. It contains
captive passwords **in plaintext**, so when you do remove it, remove it
properly:

```bash
sudo shred -u /var/lib/pi-router/router-legacy.db
```

## Rolling back

Nothing about migration is destructive to the old data — the legacy database is
moved, not modified. To go back:

```bash
sudo systemctl stop routerd routerweb
sudo systemctl disable routerd routerweb
sudo mv /var/lib/pi-router/router-legacy.db /var/lib/pi-router/router.db
sudo systemctl enable --now pi-router-admin pi-router-health.timer
```

The old `/etc/sudoers.d/pi-router-admin` must be restored too if you removed it.

## Verifying the migration was faithful

```bash
sudo sqlite3 /var/lib/pi-router/router-legacy.db \
    'select sum(rx_bytes+tx_bytes) from usage_daily'
sudo sqlite3 /var/lib/pi-router/router.db \
    'select sum(rx_bytes+tx_bytes) from usage_daily'
```

These must match exactly. Credential IDs and usernames should also correspond
one to one:

```bash
sudo sqlite3 /var/lib/pi-router/router.db 'select id, username from credentials'
```

This procedure was exercised against a copy of the live production database:
5 credentials, 3 usage rows totalling 5,178,307,237 bytes, and 342 events all
transferred with identical totals and preserved IDs.
