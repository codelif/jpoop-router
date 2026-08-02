#!/usr/bin/env bash
# Remove the relay host's half.
#
#     sudo ./uninstall.sh [relay.env]
#
# Removes only what install.sh added, restores anything it displaced, and
# leaves the account and the connector binary alone unless asked. This host
# may be doing other things; an uninstaller that tidies enthusiastically is
# worse than one that leaves a user account behind.
set -euo pipefail

here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
env_file=${1:-$here/relay.env}

if [ -r "$env_file" ]; then
	# shellcheck disable=SC1090
	set -a; . "$env_file"; set +a
fi

: "${RELAY_USER:=pi-router-relay}"
: "${CONNECTOR:=cloudflared}"
: "${PURGE:=0}"

[ "$(id -u)" = 0 ] || { echo "run as root" >&2; exit 1; }

say() { printf '  %s\n' "$*"; }

# --- services ---------------------------------------------------------------

for service in cloudflared.service pi-router-origin-relay.service; do
	if systemctl is-enabled "$service" >/dev/null 2>&1 ||
	   systemctl is-active "$service" >/dev/null 2>&1; then
		systemctl disable --now "$service" >/dev/null 2>&1 || true
		say "stopped $service"
	fi
done

# ExecStop should have removed the table; make sure, in case the unit was
# already gone when the service was stopped.
for table in pi_router_relay cloudflared_relay; do
	if nft list table ip "$table" >/dev/null 2>&1; then
		nft destroy table ip "$table"
		say "removed table $table"
	fi
done

# --- files ------------------------------------------------------------------

restore() {
	local path=$1
	if [ -f "$path.pi-router-orig" ]; then
		mv "$path.pi-router-orig" "$path"
		say "restored the previous $path"
	elif [ -e "$path" ]; then
		rm -f "$path"
		say "removed $path"
	fi
}

restore /etc/ssh/sshd_config.d/50-pi-router-relay.conf
restore /etc/ssh/pi-router-relay.keys
restore /etc/systemd/system/pi-router-origin-relay.service
[ "$CONNECTOR" = cloudflared ] && restore /etc/systemd/system/cloudflared.service

rm -rf /etc/pi-router-relay
rm -f /usr/share/doc/pi-router/remote-access.md
systemctl daemon-reload

# sshd is validated before reloading here too: this script can be run on a
# host whose sshd configuration someone else has since edited.
if sshd -t 2>/dev/null; then
	systemctl reload ssh 2>/dev/null || systemctl reload sshd 2>/dev/null || true
	say "reloaded sshd"
else
	say "sshd configuration does not validate; not reloading it"
fi

# --- optional -----------------------------------------------------------------

if [ "$PURGE" = 1 ]; then
	# The token is credential material, so it goes properly or not at all.
	if [ -f /etc/cloudflared/tunnel-token ]; then
		shred -u /etc/cloudflared/tunnel-token 2>/dev/null ||
			rm -f /etc/cloudflared/tunnel-token
		say "destroyed the tunnel token"
	fi
	rm -f /etc/cloudflared/router-ca.crt
	if id -u "$RELAY_USER" >/dev/null 2>&1; then
		userdel "$RELAY_USER" 2>/dev/null || true
		say "removed the account $RELAY_USER"
	fi
else
	say "kept the account $RELAY_USER and /etc/cloudflared (PURGE=1 removes them)"
fi

echo
say "removed. The router will keep retrying its forward until you stop"
say "pi-router-relay.service there, or set remote.mode = \"none\"."
