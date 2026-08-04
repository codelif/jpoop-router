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
# shellcheck source=cache-user-guard.sh
. "$here/cache-user-guard.sh"

# --- output -----------------------------------------------------------------

if [ -t 1 ]; then
	bold=$'\e[1m'; dim=$'\e[2m'; red=$'\e[31m'; green=$'\e[32m'
	yellow=$'\e[33m'; reset=$'\e[0m'
else
	bold=''; dim=''; red=''; green=''; yellow=''; reset=''
fi

changed=0
relay_changed=0
cache_changed=0
cache_user_created=0
changes=()

step()    { printf '%s==>%s %s\n' "$bold" "$reset" "$*"; }
same()    { printf '    %sunchanged%s  %s\n' "$dim" "$reset" "$*"; }
change()  { printf '    %schanged%s    %s\n' "$green" "$reset" "$*"
            changed=1; relay_changed=1; changes+=("$*"); }
cache_change() { printf '    %schanged%s    %s\n' "$green" "$reset" "$*"
                 changed=1; cache_changed=1; changes+=("$*"); }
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
: "${CACHE:=none}"
: "${CACHE_BINARY:=}"
: "${CACHE_BINARY_SHA256:=}"
: "${CACHE_USER:=pi-router-cache}"
: "${CACHE_PORT:=24444}"
: "${CACHE_CAPACITY_BYTES:=20000000000}"
: "${CACHE_PUBLIC_HOSTNAME:=}"

[ "$(id -u)" = 0 ] || fail "run as root"
[ -n "$RELAY_PUBKEY" ] || fail "RELAY_PUBKEY is not set"

case "$CONNECTOR" in
cloudflared | none) ;;
*) fail "CONNECTOR must be \"cloudflared\" or \"none\", not \"$CONNECTOR\"" ;;
esac
case "$CACHE" in
enabled | none) ;;
*) fail "CACHE must be \"enabled\" or \"none\", not \"$CACHE\"" ;;
esac

if [ "$CACHE" = enabled ]; then
	[[ $CACHE_USER =~ ^[a-z_][a-z0-9_-]*$ ]] || fail "CACHE_USER is not a valid system account name"
	[ "$CACHE_USER" != "$RELAY_USER" ] || fail "CACHE_USER must differ from RELAY_USER"
	[ "$CACHE_USER" != "$CONNECTOR_USER" ] || fail "CACHE_USER must differ from CONNECTOR_USER"
	[[ $CACHE_PORT =~ ^[0-9]+$ ]] && [ "$CACHE_PORT" -ge 1 ] && [ "$CACHE_PORT" -le 65535 ] || \
		fail "CACHE_PORT must be between 1 and 65535"
	[ "$CACHE_PORT" != "$RELAY_PORT" ] || fail "CACHE_PORT must differ from RELAY_PORT"
	[[ $CACHE_CAPACITY_BYTES =~ ^[1-9][0-9]*$ ]] || fail "CACHE_CAPACITY_BYTES must be positive"
	[[ $ORIGIN_ADDR =~ ^[A-Za-z0-9][A-Za-z0-9.-]*$ ]] || \
		fail "ORIGIN_ADDR cannot be used as a TLS server name"
	if [ -n "$CACHE_PUBLIC_HOSTNAME" ]; then
		[[ $CACHE_PUBLIC_HOSTNAME =~ ^[A-Za-z0-9][A-Za-z0-9.-]*$ ]] || \
			fail "CACHE_PUBLIC_HOSTNAME is not a hostname"
	fi
	[ -f "$CACHE_BINARY" ] && [ -r "$CACHE_BINARY" ] || \
		fail "CACHE_BINARY is not a readable regular file: $CACHE_BINARY"
	command -v sha256sum >/dev/null || fail "sha256sum is required when CACHE=enabled"
	command -v curl >/dev/null || fail "curl is required when CACHE=enabled"
	existing_cache_unit=/etc/systemd/system/pi-router-cache.service
	if ! check_cache_service_user "$existing_cache_unit" "$CACHE_USER"; then
		fail "existing pi-router-cache.service uses a different or ambiguous User; uninstall it before changing CACHE_USER"
	fi
fi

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
	    -e "s|@CACHE_USER@|$CACHE_USER|g" \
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

# Cache artifacts are replaced with rename(2), not written in place. Metadata
# differences count as input changes because a service that cannot read its
# fixed configuration will fail at its next unrelated restart.
cache_install_file() {
	local destination=$1 mode=$2 owner=$3 source=$4 label=${5:-$1}
	local metadata temporary
	metadata="$mode $owner"
	if [ -f "$destination" ] && cmp -s "$source" "$destination" && \
	   [ "$(stat -c '%a %U:%G' "$destination")" = "$metadata" ]; then
		same "$label"
		return 1
	fi
	if [ -e "$destination" ] && [ ! -e "$destination.pi-router-orig" ]; then
		cp -a -- "$destination" "$destination.pi-router-orig"
		warn "kept the previous $destination as $destination.pi-router-orig"
	fi
	temporary=$(mktemp "${destination%/*}/.pi-router-cache.XXXXXX")
	install -m "$mode" -o "${owner%%:*}" -g "${owner##*:}" "$source" "$temporary"
	mv -fT -- "$temporary" "$destination"
	cache_change "$label"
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

if [ "$CACHE" = enabled ]; then
	if id -u "$CACHE_USER" >/dev/null 2>&1; then
		cache_shell=$(getent passwd "$CACHE_USER" | cut -d: -f7)
		case "$cache_shell" in
		*/nologin | */false) same "user $CACHE_USER" ;;
		*) fail "existing CACHE_USER $CACHE_USER has a login shell ($cache_shell)" ;;
		esac
		[ "$(id -u "$CACHE_USER")" != 0 ] || fail "CACHE_USER must not be uid 0"
		getent group "$CACHE_USER" >/dev/null || \
			fail "existing CACHE_USER requires a same-named group"
	else
		useradd --system --user-group --shell /usr/sbin/nologin \
			--home-dir /nonexistent --no-create-home \
			--comment "pi-router public chunk cache" "$CACHE_USER"
		cache_user_created=1
		cache_change "created user $CACHE_USER"
	fi
	if connector_gid=$(getent group "$CONNECTOR_USER" | cut -d: -f3); then
		[[ " $(id -G "$CACHE_USER") " != *" $connector_gid "* ]] || \
			fail "CACHE_USER must not belong to the connector token's group"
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

if [ "$CACHE" = enabled ] && [ -e /etc/cloudflared/tunnel-token ]; then
	command -v setpriv >/dev/null || fail "setpriv is required to verify cache-user isolation"
	if setpriv --reuid "$(id -u "$CACHE_USER")" --regid "$(id -g "$CACHE_USER")" \
		--init-groups test -r /etc/cloudflared/tunnel-token; then
		fail "CACHE_USER can read /etc/cloudflared/tunnel-token; remove its connector-group access"
	fi
fi

# --- the public chunk cache -------------------------------------------------

if [ "$CACHE" = enabled ]; then
	step "public chunk cache"

	cache_work=$(mktemp -d /var/tmp/pi-router-cache.install.XXXXXX)
	cache_rollback=$(mktemp -d /var/tmp/pi-router-cache.rollback.XXXXXX)
	cache_transaction_active=0
	cleanup_cache_work() {
		if [ "$cache_transaction_active" = 1 ] && declare -F rollback_cache >/dev/null; then
			cache_transaction_active=0
			rollback_cache
		fi
		rm -rf -- "$cache_work" "$cache_rollback"
	}
	trap cleanup_cache_work EXIT

	install -m 0755 "$CACHE_BINARY" "$cache_work/routercache"
	expected_checksum=${CACHE_BINARY_SHA256,,}
	if [ -z "$expected_checksum" ] && [ -r "$CACHE_BINARY.sha256" ]; then
		expected_checksum=$(awk 'NR == 1 { print tolower($1) }' "$CACHE_BINARY.sha256")
		note "using $CACHE_BINARY.sha256"
	fi
	if [ -n "$expected_checksum" ]; then
		[[ $expected_checksum =~ ^[0-9a-f]{64}$ ]] || fail "CACHE_BINARY_SHA256 is not a SHA-256 digest"
		actual_checksum=$(sha256sum "$cache_work/routercache" | awk '{print $1}')
		[ "$actual_checksum" = "$expected_checksum" ] || fail "CACHE_BINARY checksum does not match"
	else
		warn "CACHE_BINARY has no independent SHA-256; set CACHE_BINARY_SHA256"
	fi

	if command -v readelf >/dev/null; then
		machine=$(readelf -h "$cache_work/routercache" 2>/dev/null | awk -F: '/Machine:/ { sub(/^[[:space:]]+/, "", $2); print $2 }')
		case "$(uname -m):$machine" in
		x86_64:*X86-64* | aarch64:*AArch64* | arm64:*AArch64* | armv7*:*ARM*) ;;
		*) fail "CACHE_BINARY architecture ($machine) does not match $(uname -m)" ;;
		esac
	fi

	if [ "$CONNECTOR" = cloudflared ] && [ -f /etc/cloudflared/router-ca.crt ]; then
		cache_ca_source=/etc/cloudflared/router-ca.crt
	elif [ -n "$ORIGIN_CA" ] && [ -f "$ORIGIN_CA" ]; then
		cache_ca_source=$ORIGIN_CA
	elif [ -f /etc/cloudflared/router-ca.crt ]; then
		cache_ca_source=/etc/cloudflared/router-ca.crt
	elif [ -f /etc/pi-router-cache/origin-ca.crt ]; then
		cache_ca_source=/etc/pi-router-cache/origin-ca.crt
	else
		fail "CACHE=enabled requires ORIGIN_CA or an installed router-ca.crt"
	fi
	install -m 0644 "$cache_ca_source" "$cache_work/origin-ca.crt"

	cat >"$cache_work/check.toml" <<CHECK_CONFIG
listen = "127.0.0.1:$CACHE_PORT"
cache_dir = "/var/cache/pi-router-cache"
capacity_bytes = $CACHE_CAPACITY_BYTES
origin_url = "https://127.0.0.1:$RELAY_PORT/api/browse/chunk/origin"
origin_ca_file = "$cache_work/origin-ca.crt"
origin_server_name = "$ORIGIN_ADDR"
CHECK_CONFIG
	"$cache_work/routercache" --config "$cache_work/check.toml" --check-config >/dev/null || \
		fail "staged CACHE_BINARY or generated configuration did not validate"

	cat >"$cache_work/cache.toml" <<CACHE_CONFIG
# Generated by deploy/vps/install.sh. Local edits are overwritten.
listen = "127.0.0.1:$CACHE_PORT"
cache_dir = "/var/cache/pi-router-cache"
capacity_bytes = $CACHE_CAPACITY_BYTES
origin_url = "https://127.0.0.1:$RELAY_PORT/api/browse/chunk/origin"
origin_ca_file = "/etc/pi-router-cache/origin-ca.crt"
origin_server_name = "$ORIGIN_ADDR"
CACHE_CONFIG
	render "$templates/pi-router-cache.service" >"$cache_work/pi-router-cache.service"

	cache_paths=(
		/usr/local/lib/pi-router-cache/routercache
		/etc/pi-router-cache/cache.toml
		/etc/pi-router-cache/origin-ca.crt
		/etc/systemd/system/pi-router-cache.service
	)
	cache_was_active=0
	cache_was_enabled=0
	systemctl is-active --quiet pi-router-cache.service && cache_was_active=1 || true
	systemctl is-enabled --quiet pi-router-cache.service && cache_was_enabled=1 || true
	for index in "${!cache_paths[@]}"; do
		path=${cache_paths[$index]}
		if [ -e "$path" ]; then
			cp -a -- "$path" "$cache_rollback/$index"
			touch "$cache_rollback/$index.present"
		fi
	done

	rollback_cache() {
		warn "cache verification failed; restoring the immediately previous cache deployment"
		systemctl stop pi-router-cache.service >/dev/null 2>&1 || true
		for index in "${!cache_paths[@]}"; do
			path=${cache_paths[$index]}
			if [ -e "$cache_rollback/$index.present" ]; then
				temporary=$(mktemp "${path%/*}/.pi-router-cache.rollback.XXXXXX")
				rm -f -- "$temporary"
				cp -a -- "$cache_rollback/$index" "$temporary"
				mv -fT -- "$temporary" "$path"
			else
				rm -f -- "$path"
			fi
		done
		systemctl daemon-reload
		if [ "$cache_was_enabled" = 1 ]; then
			systemctl enable pi-router-cache.service >/dev/null 2>&1 || true
		else
			systemctl disable pi-router-cache.service >/dev/null 2>&1 || true
		fi
		if [ "$cache_was_active" = 1 ]; then
			systemctl start pi-router-cache.service >/dev/null 2>&1 || \
				warn "the previous cache deployment could not be restarted"
		fi
	}

	install -d -m 0755 -o root -g root /usr/local/lib/pi-router-cache
	install -d -m 0750 -o root -g "$CACHE_USER" /etc/pi-router-cache
	install -d -m 0700 -o "$CACHE_USER" -g "$CACHE_USER" /var/cache/pi-router-cache
	if [ "$cache_user_created" = 1 ]; then
		install -m 0600 -o root -g root /dev/null /etc/pi-router-cache/.user-created
	fi
	cache_transaction_active=1
	cache_install_file /usr/local/lib/pi-router-cache/routercache 755 root:root \
		"$cache_work/routercache" "cache binary" || true
	cache_install_file /etc/pi-router-cache/cache.toml 640 "root:$CACHE_USER" \
		"$cache_work/cache.toml" "cache configuration" || true
	cache_install_file /etc/pi-router-cache/origin-ca.crt 644 root:root \
		"$cache_work/origin-ca.crt" "cache origin CA" || true
	cache_install_file /etc/systemd/system/pi-router-cache.service 644 root:root \
		"$cache_work/pi-router-cache.service" "pi-router-cache.service" || true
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
if [ "$relay_changed" = 1 ]; then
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

if [ "$CACHE" = enabled ]; then
	if ! systemctl is-enabled --quiet pi-router-cache.service; then
		systemctl enable pi-router-cache.service >/dev/null
		cache_change "enabled pi-router-cache.service"
	fi

	cache_start_error=''
	if [ "$cache_changed" = 1 ]; then
		systemctl restart pi-router-cache.service || cache_start_error="restart failed"
	elif ! systemctl is-active --quiet pi-router-cache.service; then
		systemctl start pi-router-cache.service || cache_start_error="start failed"
		[ -n "$cache_start_error" ] || cache_change "started pi-router-cache.service"
	fi

	cache_ready=0
	if [ -z "$cache_start_error" ]; then
		for _ in {1..10}; do
			if curl --fail --silent --show-error --max-time 2 \
				"http://127.0.0.1:$CACHE_PORT/healthz" >/dev/null 2>&1 && \
			   curl --fail --silent --show-error --max-time 2 \
				"http://127.0.0.1:$CACHE_PORT/readyz" >/dev/null 2>&1; then
				cache_ready=1
				break
			fi
			sleep 1
		done
	fi
	if [ -n "$cache_start_error" ] || [ "$cache_ready" != 1 ]; then
		cache_transaction_active=0
		rollback_cache
		fail "pi-router-cache failed restart, health, or readiness verification"
	fi
	[ "$cache_changed" != 1 ] || cache_change "restarted and verified pi-router-cache.service"
	cache_transaction_active=0
	rm -rf -- "$cache_work" "$cache_rollback"
	trap - EXIT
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
	local code ca_args=()
	if [ -f /etc/cloudflared/router-ca.crt ]; then
		ca_args=(--cacert /etc/cloudflared/router-ca.crt)
	elif [ -f /etc/pi-router-cache/origin-ca.crt ]; then
		ca_args=(--cacert /etc/pi-router-cache/origin-ca.crt)
	fi
	code=$(curl --silent --show-error "${ca_args[@]}" -o /dev/null -w '%{http_code}' --max-time 8 \
		--resolve "$ORIGIN_ADDR:$RELAY_PORT:127.0.0.1" \
		"https://$ORIGIN_ADDR:$RELAY_PORT/api/health" 2>/dev/null || true)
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
  cache           $CACHE${CACHE_PUBLIC_HOSTNAME:+ for $CACHE_PUBLIC_HOSTNAME}

Check it end to end with ./status.sh, and from the router with:

  sudo systemctl restart pi-router-relay.service
  sudo journalctl -u pi-router-relay -n 20

REPORT
