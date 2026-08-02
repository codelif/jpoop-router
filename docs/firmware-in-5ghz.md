# Unlocking 5 GHz channels 149–165 on the BCM43455

The Raspberry Pi 4's wireless chip is a Broadcom/Cypress BCM43455. With the
firmware Raspberry Pi OS ships, this router could not associate with the campus
access point's 5 GHz radio and was stuck on 2.4 GHz at roughly 4.5 Mbps.
Replacing the firmware and its regulatory blob with Infineon's own release
moved it to channel 165 at roughly 22 Mbps — about five times faster.

This document records what was changed, what was actually measured, and how to
verify or undo it.

---

## Why a firmware blob decides which channels exist

Three separate things have an opinion about which frequencies a Wi-Fi device
may use, and the device obeys the **intersection** of all three:

1. **The kernel's regulatory database** (`wireless-regdb`), selected by the
   country code. This is what `iw reg get` prints at the top.
2. **The firmware's own CLM blob** — "Country Locale Matrix" — a table compiled
   into a separate file that the driver uploads to the chip alongside the
   firmware. The chip enforces this itself.
3. **The driver's channel list**, derived from the two above.

The important consequence: **a CLM blob can be more restrictive than the
regulator requires, and nothing in Linux can override it.** No `iw reg set`, no
`cfg80211.ieee80211_regdom=`, no country configuration reaches past it. The
chip simply reports the channel as disabled and the supplicant never attempts
it.

That is the situation this change addresses.

---

## What was measured

### The kernel permits these frequencies for IN

```
$ iw reg get
global
country IN: DFS-UNSET
        (2402 - 2482 @ 40), (N/A, 30), (N/A)
        (5150 - 5250 @ 80), (N/A, 30), (N/A)
        (5250 - 5350 @ 80), (N/A, 24), (0 ms), DFS
        (5470 - 5725 @ 160), (N/A, 24), (0 ms), DFS
        (5725 - 5875 @ 80), (N/A, 30), (N/A)      ← channels 149–165, 30 dBm
        (5925 - 6425 @ 320), (N/A, 24), (N/A), NO-OUTDOOR
```

The band containing channels 149–165 is permitted at up to 30 dBm. The kernel
was never the constraint.

The country code is pinned at boot, in `/boot/firmware/cmdline.txt`:

```
cfg80211.ieee80211_regdom=IN
```

### The chip's channel list after the change

```
$ iw phy phy0 info
        * 5700.0 MHz [140] (disabled)
        * 5720.0 MHz [144] (disabled)
        * 5745.0 MHz [149] (20.0 dBm)
        * 5765.0 MHz [153] (20.0 dBm)
        * 5785.0 MHz [157] (20.0 dBm)
        * 5805.0 MHz [161] (20.0 dBm)
        * 5825.0 MHz [165] (20.0 dBm)
```

Channels 149–165 are enabled. Note the cap: **20 dBm, not the 30 dBm the
kernel's IN table permits.** The replacement blob is conservative, and that is
fine — the change is the difference between "usable" and "unavailable", not
between 20 dBm and 30 dBm.

### The chip's own regulatory self-report

```
$ iw reg get
phy#0
country 99: DFS-UNSET
        (2402 - 2482 @ 40), (6, 20), (N/A)
        (2474 - 2494 @ 20), (6, 20), (N/A)
        (5140 - 5360 @ 160), (6, 20), (N/A)
        (5460 - 5860 @ 160), (6, 20), (N/A)     ← covers channel 165 (5825 MHz)
```

Country `99` is the CLM's "world/manufacturer" locale. The global regulatory
domain stays `IN`; the chip separately reports what its own blob allows. The
effective permission is the intersection, which is why channel 165 works while
DFS channels 140 and 144 remain disabled.

### The resulting link

```
$ iw dev wlan0 link
Connected to 00:08:2f:f8:f8:c0 (on wlan0)
        SSID: AP1207
        freq: 5825.0
        signal: -60 dBm
        rx bitrate: 54.0 MBit/s
        tx bitrate: 54.0 MBit/s
```

54 Mbit/s is an 802.11a rate. The access point, not the Pi, is now the ceiling.

### Throughput

| Path | Before (2.4 GHz ch 6) | After (5 GHz ch 165) |
|---|---|---|
| Native routing | ~4.5 / 4.2 Mbps | 21.9 / 23.2 Mbps |
| Through the tunnel | ~4.2 Mbps | 22.0 / 19.2 Mbps |

---

## Provenance of the two blobs

Both files were extracted from the running router and compared directly.

| | Packaged (Raspberry Pi OS) | Infineon |
|---|---|---|
| Size | 2,676 bytes | 4,733 bytes |
| SHA-256 | `9823842cae9fb9a5…e29cc1` | `8fbe9fc2952e2fba…f4a328` |
| Embedded banner | `CLM DATA` · `1.29.4` | `CLM DATA` · `Cypress.CYW43455` · `1.29.4` |
| Import tool | `ClmImport: 1.39.1` | `ClmImport: 1.36.3` |
| Data version | `v2 21/11/15` | `v1 200520` |
| Build timestamp | `2021-11-15 01:32:40` | `2024-10-28 23:00:33` |
| Country entries | 118 | 241 |

The firmware image itself is Infineon's `7.45.286`, SHA-256
`eaff8d2b6d2501bb…5dadce`, replacing the packaged 609,309-byte image with a
616,233-byte one.

### A claim this document deliberately does not make

Both blobs contain a country table with an `IN` entry, and their entry bytes
differ:

```
packaged  IN → (10, 11, 10, 11, 0, 9)
infineon  IN → (17, 16, 17, 16, 0, 9)
```

It is tempting to present this as the smoking gun. **It is not.** Comparing all
118 countries present in both blobs, *every single one* differs in the same
way — because those bytes are indices into a locale table, and the Infineon
blob's table has 241 countries where the packaged one has 118, shifting every
index:

```
US → (15, 16, …) vs (30, 29, …)      GB → (8, 9, …)  vs (15, 14, …)
JP → (11, 12, …) vs (19, 18, …)      DE → (5, 6, …)  vs (9, 10, …)
```

The difference is an artifact of table size, not evidence about India's rules.
Decoding what the locale entries actually permit would require the proprietary
CLM format specification, which is not public. **The evidence for this change
is the measured runtime behaviour above, not a decoded diff.**

Equally, the "before" channel list is not reproduced here as a measurement. The
swap had already been performed when this repository was written, and measuring
the previous state means installing the old blob and rebooting the production
router. The procedure is in *Verifying from scratch* below; it has not been
executed.

---

## How the replacement is installed

The replacement goes in under a **dpkg diversion** rather than by overwriting:

```
dpkg-divert --add --rename \
    --divert /usr/lib/firmware/cypress/cyfmac43455-sdio.clm_blob.distro-package \
    /usr/lib/firmware/cypress/cyfmac43455-sdio.clm_blob
```

This matters for two reasons. The distribution's original is preserved under
the `.distro-package` name rather than destroyed, and the package manager stops
owning the path — so the next `firmware-brcm80211` upgrade cannot silently
restore the restrictive blob and undo the change at some unrelated later date.

`routerctl` additionally writes a timestamped copy (`*.pre-pi-router-<stamp>`)
before touching anything, so recovery does not depend on dpkg state surviving.

Nothing is moved until every replacement file has been verified against the
SHA-256 recorded in the configuration. Installing an unverified blob into the
path the kernel loads at boot is exactly the mistake that requires physical
access to undo.

---

## The rollback watchdog

Firmware the radio cannot load means no wireless at all — on a headless machine
that is usually reached *over that wireless*. Every firmware change is
therefore provisional:

1. `routerctl firmware apply` verifies digests, backs up, diverts, installs.
2. It writes `/var/lib/pi-router/firmware-pending` and enables
   `pi-router-firmware-rollback.timer`.
3. You reboot.
4. Three minutes after boot, `routerctl firmware check` runs. It waits up to
   90 seconds for the radio to associate and obtain an address.
   - **Associated** → the change is confirmed, the timer is disabled, the
     marker is removed.
   - **Not associated** → the diversion is reverted, the original firmware is
     restored, and the router reboots back into what was working.

This is a confirmed-commit, the same discipline used for a remote firewall
change. You do not need to be watching.

The check deliberately tests **association**, not internet reachability.
Firmware that fails to load, or that has lost the channels the access point
uses, cannot associate. Internet reachability has many other causes — a portal
outage, an expired credential — and using it here would revert perfectly good
firmware because something unrelated was down.

Two details worth knowing:

- If the rollback timer cannot be armed, `apply` reverts immediately rather
  than leaving an unprotected change in place.
- The marker is cleared *before* the rollback reboot, so firmware broken for
  some unrelated reason cannot put the router into a reboot loop.

---

## Operating it

```bash
sudo routerctl firmware status     # what is installed, and whether it matches
sudo routerctl firmware apply      # verify, back up, divert, install, arm
sudo systemctl reboot
# ...the watchdog decides automatically. To confirm early:
sudo routerctl firmware confirm
```

To go back deliberately:

```bash
sudo routerctl firmware revert
sudo systemctl reboot
```

Configuration lives under `[firmware]` in `router.toml`. It is **disabled by
default**; a deployment that does not need it never touches firmware:

```toml
[firmware]
manage         = true
confirm_window = "5m"

[[firmware.file]]
target        = "/usr/lib/firmware/cypress/cyfmac43455-sdio-standard.bin"
source        = "cyfmac43455-sdio-standard.bin"
sha256        = "eaff8d2b6d2501bb5c477ba343900c7487af915898eac13bc91b33b1285dadce"
divert_suffix = ".distro-package"

[[firmware.file]]
target        = "/usr/lib/firmware/cypress/cyfmac43455-sdio.clm_blob"
source        = "cyfmac43455-sdio.clm_blob"
sha256        = "8fbe9fc2952e2fbab062a142c1ea3e261cd74604761e12f304781b911df4a328"
divert_suffix = ".distro-package"
```

The replacement files go in `/usr/share/pi-router/firmware/`. They are **not**
shipped in the package — they are vendor binaries with their own licensing, and
baking one board's firmware into a general package would be wrong.

---

## Verifying from scratch

To establish the before-and-after directly, on a router you are willing to
disturb:

```bash
# 1. Record the current state.
iw reg get
iw phy phy0 info | grep -A40 Frequencies

# 2. Restore the distribution firmware and reboot.
sudo routerctl firmware revert && sudo systemctl reboot

# 3. Measure again. Channels 149–165 should now read (disabled).
iw phy phy0 info | grep -E '57[0-9]{2}|58[0-9]{2}'

# 4. Reapply and reboot.
sudo routerctl firmware apply && sudo systemctl reboot

# 5. Measure once more; 149–165 should read (20.0 dBm).
```

Do this from the LAN side or a serial console, never over the campus uplink:
step 2 disconnects it.

---

## Caveats, stated plainly

- **This firmware is not Raspberry Pi board-qualified.** It is Infineon's
  release for the CYW43455 silicon, not the Raspberry Pi Foundation's tested
  build for this board. It has been stable in this deployment; that is
  evidence, not a guarantee.
- **The 20 dBm cap is below what IN permits.** The replacement is more
  conservative than the regulator on power, while being less conservative on
  channel availability.
- **Regulatory compliance is the operator's responsibility.** This change makes
  the hardware use channels the kernel's own IN table already lists as
  permitted. It is not a way to use frequencies a regulator prohibits, and
  should not be used as one.
- **The upstream access point is now the bottleneck.** AP1207 negotiates
  54 Mbit/s, an 802.11a rate. Further gains need a better access point, not
  more firmware work.

## References

- `iw reg get`, `iw phy phy0 info` — the two commands that show whether a
  channel is genuinely available
- `/boot/firmware/cmdline.txt` — where the country code is pinned
- `internal/firmware/` — apply, revert, and the watchdog
- `docs/operations.md` — recovery procedures
