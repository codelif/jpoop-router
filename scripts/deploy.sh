#!/usr/bin/env bash
#
# Install a built .deb on the router and verify it came back healthy.
#
# The router is usually reached over the very network it is about to
# reconfigure, so this script is built around one rule: never leave the router
# in a state nobody can reach. It records what was installed before, verifies
# afterwards, and puts the previous version back if verification fails.
set -euo pipefail

HOST="${1:?usage: deploy.sh <ssh-host> <dist-dir> <version>}"
DIST="${2:?}"
VERSION="${3:?}"

# One connection for the whole deploy.
#
# This script talks to the router around thirty times, and every one of those
# was a full TCP handshake, key exchange, and authentication — a fifth of a
# second each over a wireless hop, spent to run commands that take
# milliseconds. Multiplexing opens the connection once and runs the rest as
# channels on it.
#
# The control socket lives in a directory made here rather than in ~/.ssh, so
# nothing is left behind in the operator's configuration, and it is closed
# explicitly on exit rather than left to ControlPersist.
CONTROL_DIR=$(mktemp -d "${TMPDIR:-/tmp}/pi-router-deploy.XXXXXX")
SSH_OPTS=(
	-o ConnectTimeout=10
	-o BatchMode=yes
	-o ControlMaster=auto
	-o ControlPath="$CONTROL_DIR/%C"
	-o ControlPersist=60
)
REMOTE_DIR=/var/cache/pi-router-deploy

cleanup() {
	ssh "${SSH_OPTS[@]}" -O exit "$HOST" 2>/dev/null || true
	rm -rf "$CONTROL_DIR"
}
trap cleanup EXIT

say() { printf '\033[1m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m==>\033[0m %s\n' "$*" >&2; }
die() { printf '\033[1;31m==>\033[0m %s\n' "$*" >&2; exit 1; }

# Name the package rather than picking the newest-looking one. Globbing and
# taking the last match sorts "0.1.0-10-gabc_arm64.deb" *before*
# "0.1.0_arm64.deb", because '-' precedes '_' — so a release build left in
# dist/ would be deployed in place of the version that was just built, and the
# deploy would report success having shipped something else entirely.
package="$DIST/pi-router_${VERSION}_arm64.deb"
[[ -f "$package" ]] || die "no package for $VERSION in $DIST; run make deb"

say "Deploying $(basename "$package") to $HOST"

# --- pre-flight ------------------------------------------------------------

ssh "${SSH_OPTS[@]}" "$HOST" true \
	|| die "cannot reach $HOST over ssh"

# Record what is installed now, so rollback has something to go back to.
previous=$(ssh "${SSH_OPTS[@]}" "$HOST" \
	"dpkg-query -W -f='\${Version}' pi-router 2>/dev/null || true")

if [[ -n "$previous" ]]; then
	say "Currently installed: $previous"
else
	say "No existing installation; this is a first install"
fi

# --- transfer --------------------------------------------------------------

ssh "${SSH_OPTS[@]}" "$HOST" "sudo mkdir -p $REMOTE_DIR && sudo chown \$(id -u) $REMOTE_DIR"
scp "${SSH_OPTS[@]}" -q "$package" "$HOST:$REMOTE_DIR/"
remote_package="$REMOTE_DIR/$(basename "$package")"

# Keep the outgoing package so a rollback does not need this workstation.
if [[ -n "$previous" ]]; then
	ssh "${SSH_OPTS[@]}" "$HOST" \
		"sudo cp -n $REMOTE_DIR/pi-router_${previous}_arm64.deb $REMOTE_DIR/rollback.deb 2>/dev/null || true"
fi

# --- install ---------------------------------------------------------------

# --force-confold, always. /etc/pi-router/router.toml is a conffile, so dpkg
# stops to ask what to do whenever the router's copy differs from the
# package's — which is every deployment, because the package ships the example
# and the router holds a real site. A deploy runs with no terminal, so an
# unanswered prompt is an aborted install; and the only acceptable answer is
# "keep the router's own configuration" anyway. --force-confdef lets dpkg take
# its default for any other conffile, none of which this package owns.
# --reinstall matters more than it looks. During development the version is
# derived from the git description and does not change between builds, and apt
# treats "same version already installed" as nothing to do — so the new
# binaries never land, the services are never restarted, and the deploy
# reports success having changed nothing at all.
say "Installing"
ssh "${SSH_OPTS[@]}" "$HOST" "sudo DEBIAN_FRONTEND=noninteractive apt-get install -y \
	--allow-downgrades --reinstall \
	-o Dpkg::Options::=--force-confold \
	-o Dpkg::Options::=--force-confdef \
	$remote_package" \
	|| die "installation failed; the previous version is still in place"

# --- verify ----------------------------------------------------------------
#
# A package that installs cleanly can still be broken: the point of verifying
# is to catch a daemon that starts and immediately fails, or a console that
# never binds.

say "Verifying"
healthy=false

# Ask the configuration where the console listens rather than guessing. It
# binds one address — the router's downstream address — so neither loopback
# nor "the first address hostname -I prints" reaches it, and a check that
# probes those can only ever fail, rolling back a deployment that was fine.
listen=$(ssh "${SSH_OPTS[@]}" "$HOST" \
	"sudo sed -n 's/^[[:space:]]*listen[[:space:]]*=[[:space:]]*\"\([^\"]*\)\".*/\1/p' \
	 /etc/pi-router/router.toml | head -1")
[[ -n "$listen" ]] || die "could not read web.listen from /etc/pi-router/router.toml"
say "Console should answer on https://$listen"

# One command per attempt, and the first one runs immediately.
#
# This loop used to sleep three seconds before looking, then ask three
# separate questions over three separate connections. The services are
# restarted by the package's own postinstall, so by the time apt has returned
# they are usually already up — which made that first sleep three seconds
# spent, every deploy, waiting for something that had already happened.
#
# The three checks are one remote command because they are one question:
# either the console answers or the deploy is not finished. The unit checks
# stay because they name which half is wrong when it does not.
for attempt in $(seq 1 20); do
	if ssh "${SSH_OPTS[@]}" "$HOST" "
		systemctl is-active --quiet routerd || exit 1
		systemctl is-active --quiet routerweb || exit 2
		# The console answering means the whole chain works: TLS is up, the
		# socket is bound, and the daemon is responding on it.
		curl -fsS --max-time 5 --insecure https://$listen/api/health >/dev/null 2>&1 || exit 3
	"; then
		healthy=true
		break
	fi

	printf '  attempt %d/20\n' "$attempt"
	sleep 3
done

if [[ "$healthy" != true ]]; then
	warn "The router did not come back healthy."
	ssh "${SSH_OPTS[@]}" "$HOST" \
		"sudo journalctl -u routerd -u routerweb -n 40 --no-pager" || true

	if [[ -z "$previous" ]]; then
		die "This was a first install, so there is nothing to roll back to. \
Fix the configuration and re-run, or remove the package."
	fi
	# Reinstalling the version that just failed is not a rollback; saying so
	# would be worse than useless to whoever is reading this at the time.
	if [[ "$previous" == "$VERSION" ]]; then
		die "The version that failed is the version that was already installed, \
so there is nothing to roll back to. Fix it and re-run."
	fi

	warn "Rolling back to $previous"
	if ssh "${SSH_OPTS[@]}" "$HOST" \
		"sudo DEBIAN_FRONTEND=noninteractive apt-get install -y \
		--allow-downgrades --reinstall \
		-o Dpkg::Options::=--force-confold \
		-o Dpkg::Options::=--force-confdef \
		$REMOTE_DIR/pi-router_${previous}_arm64.deb"; then
		die "Rolled back to $previous. The router should be reachable again."
	fi
	die "Rollback also failed. The router needs attention: \
ssh $HOST and check 'systemctl status routerd'."
fi

say "Healthy"

# --- summary ---------------------------------------------------------------

ssh "${SSH_OPTS[@]}" "$HOST" "sudo routerctl status" || true

# Firmware and network convergence are deliberately NOT run here. Both can
# disconnect the router, and a deploy should be a boring, repeatable step.
if ssh "${SSH_OPTS[@]}" "$HOST" \
	"sudo routerctl converge --dry-run 2>/dev/null | grep -q 'would apply'"; then
	echo
	warn "The running configuration has drifted from site.toml."
	warn "Review it with:  make converge-check"
	warn "Apply it with:   make converge"
fi

echo
say "Deployed $VERSION to $HOST"
