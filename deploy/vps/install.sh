#!/usr/bin/env bash
# Install the relay host's half of remote access.
#
# Run on the relay host as root:
#
#     sudo ./install.sh relay.env
#
# Idempotent: it reads what is there, changes what differs, and says which is
# which. Safe to run on a host that is doing other things — every file it
# writes is its own, every rule it installs is in its own table, and the one
# piece of shared configuration it touches (sshd) is a scoped drop-in that is
# validated before anything is reloaded.
set -euo pipefail

here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
templates="$here/templates"

# --- output -----------------------------------------------------------------

if [ -t 1 ]; then
	bold=$'\e[1m'; dim=$'\e[2m'; red=$'\e[31m'; green=$'\e[32m'
	yellow=$'\e[33m'; reset=$'\e[0m'
else
	bold=''; dim=''; red=''; green=''; yellow=''; reset=''
fi

changed=0
changes=()

step()    { printf '%s==>%s %s\n' "$bold" "$reset" "$*"; }
same()    { printf '    %sunchanged%s  %s\n' "$dim" "$reset" "$*"; }
change()  { printf '    %schanged%s    %s\n' "$green" "$reset" "$*"
            changed=1; changes+=("$*"); }
warn()    { printf '    %swarning%s    %s\n' "$yellow" "$reset" "$*" >&2; }
note()    { printf '    %s%s%s\n' "$dim" "$*" "$reset"; }
fail()    { printf '%serror:%s %s\n' "$red" "$reset" "$*" >&2; exit 1; }

# --- configuration ----------------------------------------------------------

env_file=${1:-$here/relay.env}
[ -r "$env_file" ] || fail "cannot read $env_file (copy relay.example.env)"

# shellcheck disable=SC1090
set -a; . "$env_file"; set +a

: "${RELAY_USER:=pi-router-relay}"
: "${RELAY_PORT:=24443}"
: "${RELAY_LEGACY_USERS:=}"
: "${CONNECTOR:=cloudflared}"
: "${CONNECTOR_USER:=cloudflared}"
: "${CLOUDFLARED_METRICS:=127.0.0.1:20241}"
: "${ORIGIN_ADDR:=192.168.50.1}"
: "${ORIGIN_PORT:=443}"
: "${ORIGIN_CA:=}"
: "${RELAY_PUBKEY:=}"

[ "$(id -u)" = 0 ] || fail "run as root"
[ -n "$RELAY_PUBKEY" ] || fail "RELAY_PUBKEY is not set"

case "$CONNECTOR" in
cloudflared | none) ;;
*) fail "CONNECTOR must be \"cloudflared\" or \"none\", not \"$CONNECTOR\"" ;;
esac

command -v nft >/dev/null || fail "nftables is not installed"
command -v sshd >/dev/null || command -v /usr/sbin/sshd >/dev/null || \
	fail "an SSH server is not installed"
sshd_binary=$(command -v sshd || echo /usr/sbin/sshd)

# The router's public key, given either inline or as a path.
if [ -f "$RELAY_PUBKEY" ]; then
	relay_pubkey=$(tr -d '\r' <"$RELAY_PUBKEY" | grep -m1 '^ssh-' || true)
else
	relay_pubkey=$(printf '%s' "$RELAY_PUBKEY" | tr -d '\r')
fi
case "$relay_pubkey" in
ssh-*) ;;
*) fail "RELAY_PUBKEY is neither an ssh public key nor a file containing one" ;;
esac
# Restrictions belong to us, not to whatever was pasted in.
relay_pubkey=$(printf '%s' "$relay_pubkey" | awk '{print $1, $2, $3}')

# --- helpers ----------------------------------------------------------------

# render substitutes @NAME@ placeholders in a template.
render() {
	sed -e "s|@LEGACY_USERS@|$legacy_users|g" \
	    -e "s|@RELAY_USER@|$RELAY_USER|g" \
	    -e "s|@RELAY_PORT@|$RELAY_PORT|g" \
	    -e "s|@CONNECTOR_USER@|$CONNECTOR_USER|g" \
	    -e "s|@CLOUDFLARED_METRICS@|$CLOUDFLARED_METRICS|g" \
	    -e "s|@ORIGIN_ADDR@|$ORIGIN_ADDR|g" \
	    -e "s|@ORIGIN_PORT@|$ORIGIN_PORT|g" \
	    "$1"
}

# install_file writes content only when it differs, keeping one backup of
# whatever was there before. The backup matters: on a shared host, the file
# this replaces may be someone else's working configuration.
install_file() {
	local destination=$1 mode=$2 owner=$3 content=$4 label=${5:-$1}

	if [ -f "$destination" ] && \
	   [ "$(cat "$destination")" = "$content" ]; then
		chmod "$mode" "$destination"
		chown "$owner" "$destination"
		same "$label"
		return 1
	fi

	if [ -f "$destination" ] && [ ! -f "$destination.pi-router-orig" ]; then
		cp -a "$destination" "$destination.pi-router-orig"
		warn "kept the previous $destination as $destination.pi-router-orig"
	fi

	install -D -m "$mode" -o "${owner%%:*}" -g "${owner##*:}" \
		/dev/null "$destination"
	printf '%s\n' "$content" >"$destination"
	change "$label"
	return 0
}

# --- accounts ---------------------------------------------------------------

step "accounts"

if id -u "$RELAY_USER" >/dev/null 2>&1; then
	same "user $RELAY_USER"
else
	# No home, no shell, no password. The account is a name for a uid that is
	# allowed to hold one forward.
	useradd --system --shell /usr/sbin/nologin \
		--home-dir /nonexistent --no-create-home \
		--comment "pi-router reverse relay" "$RELAY_USER"
	change "created user $RELAY_USER"
fi

if [ "$CONNECTOR" = cloudflared ]; then
	if id -u "$CONNECTOR_USER" >/dev/null 2>&1; then
		same "user $CONNECTOR_USER"
	else
		useradd --system --shell /usr/sbin/nologin \
			--home-dir /nonexistent --no-create-home \
			--comment "Cloudflare tunnel connector" "$CONNECTOR_USER"
		change "created user $CONNECTOR_USER"
	fi
fi

# Accounts a previous deployment used for the forward. They get the keepalive
# and nothing else — they are ordinary login accounts, and the relay account's
# policy would replace their authorized_keys and refuse them a terminal.
legacy_users=''
for legacy in $RELAY_LEGACY_USERS; do
	if ! id -u "$legacy" >/dev/null 2>&1; then
		warn "RELAY_LEGACY_USERS names $legacy, which does not exist"
		continue
	fi
	[ "$legacy" = "$RELAY_USER" ] && continue
	legacy_users="${legacy_users:+$legacy_users,}$legacy"
done
[ -z "$legacy_users" ] || \
	warn "the keepalive also applies to: $legacy_users"

# --- the authorised key -----------------------------------------------------

step "authorised key"

# permitlisten is the load-bearing restriction: with it, this key can publish
# one loopback port and nothing else. Without it, a key that can forward is a
# key that can reach anything this host can reach.
key_line="restrict,port-forwarding,permitlisten=\"127.0.0.1:$RELAY_PORT\" $relay_pubkey"
install_file /etc/ssh/pi-router-relay.keys 0644 root:root "$key_line" \
	"/etc/ssh/pi-router-relay.keys" || true

# --- ssh policy -------------------------------------------------------------

step "ssh policy"

include_dir=/etc/ssh/sshd_config.d
if ! grep -qs "^[[:space:]]*Include[[:space:]]\+$include_dir/\*.conf" \
	/etc/ssh/sshd_config; then
	fail "/etc/ssh/sshd_config does not include $include_dir/*.conf; add it first"
fi

policy=$(render "$templates/sshd-pi-router-relay.conf")
if [ -n "$legacy_users" ]; then
	policy=$policy$'\n'$(render "$templates/sshd-pi-router-relay-legacy.conf")
fi
# Always last: an unterminated Match block would make the rest of the host's
# sshd configuration conditional on this account.
policy=$policy$'\n'$(render "$templates/sshd-pi-router-relay-close.conf")

sshd_drop_in=$include_dir/50-pi-router-relay.conf
if install_file "$sshd_drop_in" 0644 root:root "$policy" "$sshd_drop_in"; then

	# Validate before reloading, and take the file back out if it does not
	# parse. Locking an operator out of a host over a keepalive setting would
	# be a poor trade.
	if ! "$sshd_binary" -t 2>/tmp/pi-router-sshd-check; then
		cat /tmp/pi-router-sshd-check >&2
		if [ -f "$sshd_drop_in.pi-router-orig" ]; then
			mv "$sshd_drop_in.pi-router-orig" "$sshd_drop_in"
		else
			rm -f "$sshd_drop_in"
		fi
		rm -f /tmp/pi-router-sshd-check
		fail "the ssh configuration did not validate; nothing was reloaded"
	fi
	rm -f /tmp/pi-router-sshd-check

	# Reload, never restart: a restart drops the session running this script,
	# and quite possibly the forward this is all for.
	systemctl reload ssh 2>/dev/null || systemctl reload sshd 2>/dev/null || \
		warn "could not reload sshd; do it by hand"
	change "reloaded sshd"
fi

# --- the origin redirect ----------------------------------------------------

step "origin redirect"

install -d -m 0755 /etc/pi-router-relay
install_file /etc/pi-router-relay/origin-relay.nft 0644 root:root \
	"$(render "$templates/pi-router-origin-relay.nft")" \
	"/etc/pi-router-relay/origin-relay.nft" || true

install_file /etc/systemd/system/pi-router-origin-relay.service 0644 root:root \
	"$(render "$templates/pi-router-origin-relay.service")" \
	"pi-router-origin-relay.service" || true

# --- the connector ----------------------------------------------------------

if [ "$CONNECTOR" = cloudflared ]; then
	step "connector"

	command -v cloudflared >/dev/null || \
		fail "cloudflared is not installed; install it or set CONNECTOR=none"

	install -d -m 0750 -o root -g "$CONNECTOR_USER" /etc/cloudflared

	if [ -n "${CLOUDFLARED_TOKEN_FILE:-}" ] && [ -f "$CLOUDFLARED_TOKEN_FILE" ]; then
		token=$(tr -d '\r\n' <"$CLOUDFLARED_TOKEN_FILE")
		install_file /etc/cloudflared/tunnel-token 0640 "root:$CONNECTOR_USER" \
			"$token" "the tunnel token" || true
	elif [ -f /etc/cloudflared/tunnel-token ]; then
		same "the tunnel token (kept the installed one)"
	else
		fail "CLOUDFLARED_TOKEN_FILE is not readable and no token is installed"
	fi

	if [ -n "$ORIGIN_CA" ] && [ -f "$ORIGIN_CA" ]; then
		install_file /etc/cloudflared/router-ca.crt 0644 root:root \
			"$(cat "$ORIGIN_CA")" "the origin CA certificate" || true
	elif [ -f /etc/cloudflared/router-ca.crt ]; then
		same "the origin CA certificate (kept the installed one)"
	else
		warn "no origin CA installed; the connector cannot verify the console"
	fi

	install_file /etc/systemd/system/cloudflared.service 0644 root:root \
		"$(render "$templates/cloudflared.service")" "cloudflared.service" || true
fi

# --- documentation ----------------------------------------------------------

# Both units point at this path in their Documentation=, so it is worth
# having. Beside the installer when it was copied here, in the repository
# otherwise.
for candidate in "$here/remote-access.md" "$here/../../docs/remote-access.md"; do
	if [ -f "$candidate" ]; then
		install -D -m 0644 "$candidate" /usr/share/doc/pi-router/remote-access.md
		break
	fi
done

# --- services ---------------------------------------------------------------

step "services"

systemctl daemon-reload

services=(pi-router-origin-relay.service)
[ "$CONNECTOR" = cloudflared ] && services+=(cloudflared.service)

for service in "${services[@]}"; do
	systemctl is-enabled "$service" >/dev/null 2>&1 || {
		systemctl enable "$service" >/dev/null
		change "enabled $service"
	}
done

# Restart only what changed, and only after everything is written: restarting
# the connector mid-install would take remote access down for no reason.
if [ "$changed" = 1 ]; then
	for service in "${services[@]}"; do
		systemctl restart "$service"
	done
	change "restarted ${services[*]}"
else
	for service in "${services[@]}"; do
		systemctl is-active "$service" >/dev/null 2>&1 || {
			systemctl start "$service"
			change "started $service"
		}
	done
fi

# --- a previous deployment --------------------------------------------------
#
# The implementation this replaces installed the same redirect under a
# different table name. Left in place the two do not conflict — the rules are
# identical, so traffic still arrives — but two owners of one behaviour is how
# a host ends up with a rule nobody can account for.
#
# Removed last, and only once the replacement is installed and running, so the
# redirect is never absent in between.

step "previous deployment"

if nft list table ip cloudflared_relay >/dev/null 2>&1; then
	nft destroy table ip cloudflared_relay
	change "removed the superseded cloudflared_relay table"
	if [ -f /etc/cloudflared/pi-router-origin-relay.nft ]; then
		mv /etc/cloudflared/pi-router-origin-relay.nft \
			/etc/cloudflared/pi-router-origin-relay.nft.superseded
		change "retired /etc/cloudflared/pi-router-origin-relay.nft"
	fi
else
	same "no superseded rules"
fi

# --- a stranded forward -----------------------------------------------------
#
# The failure this exists for: an sshd session that lost its client without
# closing its socket still holds the forwarded port, and every reconnection
# the router makes is refused until sshd reaps it. The policy installed above
# prevents it recurring, but a session predating that policy inherits the old,
# effectively infinite, timeout — so an install that leaves it in place fixes
# nothing an operator can see.

step "the forward"

# Whether the port is held tells you nothing useful: a stranded session holds
# it exactly as a working one does, and its TCP connection stays ESTABLISHED
# because the kernel has not yet noticed the peer is gone. The question worth
# asking is whether the port carries traffic, so ask that.
carries_traffic() {
	command -v curl >/dev/null || return 0   # cannot tell; assume it does
	local code
	code=$(curl -sk -o /dev/null -w '%{http_code}' --max-time 8 \
		"https://127.0.0.1:$RELAY_PORT/api/health" 2>/dev/null || true)
	[ -n "$code" ] && [ "$code" != 000 ]
}

holder=$(ss -Hltnp "sport = :$RELAY_PORT" 2>/dev/null || true)

if [ -z "$holder" ]; then
	same "port $RELAY_PORT is free; the router has not connected yet"
elif ! printf '%s' "$holder" | grep -q '"sshd"'; then
	warn "port $RELAY_PORT is held by something that is not sshd:"
	printf '      %s\n' "$holder" >&2
	warn "the forward cannot be established until that is resolved"
elif carries_traffic; then
	same "the forward is up and carrying traffic"
else
	pid=$(printf '%s' "$holder" | grep -o 'pid=[0-9]*' | head -1 | cut -d= -f2)
	owner=$(ps -o user= -p "$pid" 2>/dev/null | tr -d ' ')

	# Only ever a session belonging to an account this deployment authorises.
	# A stranded forward is useless by definition, so closing it costs
	# nothing — but that reasoning holds only for sessions that are this
	# forward, and the check is what keeps it that way.
	permitted=" $RELAY_USER ${legacy_users//,/ } "
	if [ -n "$pid" ] && [ -n "$owner" ] && [[ $permitted == *" $owner "* ]]; then
		kill "$pid" 2>/dev/null || true
		sleep 2
		change "closed a stranded forward held by $owner (pid $pid)"
		note "the router reconnects on its next restart, within a minute"
	else
		warn "port $RELAY_PORT is held by a session carrying no traffic,"
		warn "owned by ${owner:-an unknown account} (pid ${pid:-?})."
		warn "It is not one of this deployment's accounts, so it was left alone."
	fi
fi

# --- report -----------------------------------------------------------------

echo
if [ "$changed" = 1 ]; then
	step "applied ${#changes[@]} changes"
else
	step "already converged; nothing changed"
fi

cat <<REPORT

  relay account   $RELAY_USER, key restricted to 127.0.0.1:$RELAY_PORT
  origin          $ORIGIN_ADDR:$ORIGIN_PORT redirected for uid $(id -u "$CONNECTOR_USER" 2>/dev/null || echo '?')
  connector       $CONNECTOR

Check it end to end with ./status.sh, and from the router with:

  sudo systemctl restart pi-router-relay.service
  sudo journalctl -u pi-router-relay -n 20

REPORT
