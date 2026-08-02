#!/usr/bin/env bash
#
# Reinstall the previously deployed package on the router.
set -euo pipefail

HOST="${1:?usage: rollback.sh <ssh-host>}"
SSH_OPTS=(-o ConnectTimeout=10 -o BatchMode=yes)
REMOTE_DIR=/var/cache/pi-router-deploy

say() { printf '\033[1m==>\033[0m %s\n' "$*"; }
die() { printf '\033[1;31m==>\033[0m %s\n' "$*" >&2; exit 1; }

current=$(ssh "${SSH_OPTS[@]}" "$HOST" \
	"dpkg-query -W -f='\${Version}' pi-router 2>/dev/null || true")
[[ -n "$current" ]] || die "pi-router is not installed on $HOST"

say "Currently installed: $current"

# Every package this workstation has ever deployed is kept on the router, so a
# rollback works even from a different machine.
mapfile -t available < <(ssh "${SSH_OPTS[@]}" "$HOST" \
	"ls -1t $REMOTE_DIR/pi-router_*.deb 2>/dev/null || true")

[[ ${#available[@]} -gt 0 ]] || die "no cached packages found in $REMOTE_DIR on $HOST"

target=""
for package in "${available[@]}"; do
	# Skip the version that is installed now; we want the one before it.
	if [[ "$package" != *"_${current}_"* ]]; then
		target="$package"
		break
	fi
done

[[ -n "$target" ]] || die "only the currently installed version is cached; nothing to roll back to"

say "Rolling back to $(basename "$target")"
read -rp "Continue? [y/N] " answer
[[ "$answer" =~ ^[Yy] ]] || die "cancelled"

# Keep the router's own configuration, as the deploy does. A rollback that
# reverted the site configuration along with the binaries would be a second,
# unasked-for change at exactly the moment someone is trying to undo one.
ssh "${SSH_OPTS[@]}" "$HOST" "sudo DEBIAN_FRONTEND=noninteractive apt-get install -y \
	--allow-downgrades --reinstall \
	-o Dpkg::Options::=--force-confold \
	-o Dpkg::Options::=--force-confdef \
	$target"

sleep 5
ssh "${SSH_OPTS[@]}" "$HOST" "sudo routerctl status" || true
say "Rolled back"
