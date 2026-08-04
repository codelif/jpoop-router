#!/usr/bin/env bash
# Report the state of the relay host's half, one line per thing that can fail.
#
#     sudo ./status.sh [relay.env]
#
# Written to be read top to bottom: the checks follow the path a request takes,
# so the first failing line is the first thing that is wrong.
set -uo pipefail

here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
env_file=${1:-$here/relay.env}

if [ -r "$env_file" ]; then
	# shellcheck disable=SC1090
	set -a; . "$env_file"; set +a
fi

: "${RELAY_USER:=pi-router-relay}"
: "${RELAY_PORT:=24443}"
: "${CONNECTOR:=cloudflared}"
: "${CONNECTOR_USER:=cloudflared}"
: "${ORIGIN_ADDR:=192.168.50.1}"
: "${ORIGIN_PORT:=443}"
: "${CACHE:=none}"
: "${CACHE_USER:=pi-router-cache}"
: "${CACHE_PORT:=24444}"
: "${CACHE_CAPACITY_BYTES:=20000000000}"

if [ -t 1 ]; then
	green=$'\e[32m'; red=$'\e[31m'; yellow=$'\e[33m'; dim=$'\e[2m'; reset=$'\e[0m'
else
	green=''; red=''; yellow=''; dim=''; reset=''
fi

failures=0

ok()   { printf '  %s✓%s %-28s %s\n' "$green" "$reset" "$1" "${2:-}"; }
bad()  { printf '  %s✗%s %-28s %s\n' "$red" "$reset" "$1" "${2:-}"; failures=$((failures + 1)); }
note() { printf '  %s·%s %-28s %s\n' "$yellow" "$reset" "$1" "${2:-}"; }

origin_ca_args=()
if [ -f /etc/cloudflared/router-ca.crt ]; then
	origin_ca_args=(--cacert /etc/cloudflared/router-ca.crt)
elif [ -f /etc/pi-router-cache/origin-ca.crt ]; then
	origin_ca_args=(--cacert /etc/pi-router-cache/origin-ca.crt)
fi

check_file() {
	local label=$1 path=$2 mode=$3 owner=$4 executable=${5:-0}
	if [ ! -f "$path" ]; then
		bad "$label" "$path is missing"
		return 1
	fi
	actual=$(stat -c '%a %U:%G' "$path" 2>/dev/null)
	if [ "$actual" != "$mode $owner" ]; then
		bad "$label" "$path is $actual, expected $mode $owner"
		return 1
	fi
	if [ "$executable" = 1 ] && [ ! -x "$path" ]; then
		bad "$label" "$path is not executable"
		return 1
	fi
	ok "$label" "$path ($mode $owner)"
}

printf '%spi-router relay host%s\n\n' "$dim" "$reset"

# 1. The account exists, and its key is restricted.
if id -u "$RELAY_USER" >/dev/null 2>&1; then
	ok "relay account" "$RELAY_USER (uid $(id -u "$RELAY_USER"))"
else
	bad "relay account" "$RELAY_USER does not exist"
fi

keys=/etc/ssh/pi-router-relay.keys
if [ -f "$keys" ]; then
	if grep -q "permitlisten=\"127.0.0.1:$RELAY_PORT\"" "$keys"; then
		ok "authorised key" "restricted to 127.0.0.1:$RELAY_PORT"
	else
		bad "authorised key" "present but not restricted to port $RELAY_PORT"
	fi
else
	bad "authorised key" "$keys is missing"
fi

# 2. The policy that stops a dead session holding the port.
interval=$(sshd -T -C "user=$RELAY_USER,host=localhost,addr=127.0.0.1" 2>/dev/null |
	awk '/^clientaliveinterval/ {print $2}')
case "$interval" in
"" ) bad "ssh keepalive policy" "could not read the effective sshd configuration" ;;
0  ) bad "ssh keepalive policy" "ClientAliveInterval is 0; a dead forward holds the port for hours" ;;
*  ) ok "ssh keepalive policy" "ClientAliveInterval ${interval}s" ;;
esac

# 3. The forward itself — and whether it carries anything.
#
# A session that lost its client holds the port exactly as a working one does,
# and stays ESTABLISHED until the kernel notices. So the listener is checked
# for existence and then for whether anything is behind it.
listener=$(ss -Hltnp "sport = :$RELAY_PORT" 2>/dev/null)
if [ -z "$listener" ]; then
	bad "reverse forward" "nothing is listening on 127.0.0.1:$RELAY_PORT"
elif ! printf '%s' "$listener" | grep -q '"sshd"'; then
	bad "reverse forward" "port $RELAY_PORT is held by something other than sshd"
else
	code=$(curl --silent --show-error "${origin_ca_args[@]}" \
		-o /dev/null -w '%{http_code}' --max-time 8 \
		--resolve "$ORIGIN_ADDR:$RELAY_PORT:127.0.0.1" \
		"https://$ORIGIN_ADDR:$RELAY_PORT/api/health" 2>/dev/null)
	case "$code" in
	000 | "") bad "reverse forward" "held by sshd but carrying nothing — stranded session; rerun install.sh" ;;
	*)        ok  "reverse forward" "carrying traffic (HTTP $code)" ;;
	esac
fi

# 4. The redirect that takes the connector's origin traffic into it.
if nft list table ip pi_router_relay >/dev/null 2>&1; then
	rule=$(nft list table ip pi_router_relay | grep -c 'dnat to' || true)
	if [ "$rule" -gt 0 ]; then
		ok "origin redirect" "$ORIGIN_ADDR:$ORIGIN_PORT → 127.0.0.1:$RELAY_PORT"
	else
		bad "origin redirect" "the table exists but holds no redirect"
	fi
else
	bad "origin redirect" "table pi_router_relay is absent"
fi

if nft list table ip cloudflared_relay >/dev/null 2>&1; then
	note "superseded rules" "cloudflared_relay is still installed; rerun install.sh"
fi

# 5. The connector, and whether it can actually reach the console.
if [ "$CONNECTOR" = cloudflared ]; then
	if systemctl is-active --quiet cloudflared.service; then
		since=$(systemctl show -p ActiveEnterTimestamp --value cloudflared.service)
		ok "connector" "running since ${since:-unknown}"
	else
		bad "connector" "cloudflared.service is $(systemctl is-active cloudflared.service)"
	fi

	# The connector's own view, which is the one that matters: it reports the
	# origin as unreachable long before anyone notices the console is down.
	recent=$(journalctl -u cloudflared --since '-10 min' --no-pager 2>/dev/null |
		grep -c 'Unable to reach the origin' || true)
	if [ "${recent:-0}" -gt 0 ]; then
		bad "origin reachability" "$recent origin errors in the last 10 minutes"
	else
		ok "origin reachability" "no origin errors in the last 10 minutes"
	fi
fi

# 6. End to end, as the connector would do it: same address, same uid.
if id -u "$CONNECTOR_USER" >/dev/null 2>&1 && command -v curl >/dev/null; then
	code=$(setpriv --reuid "$(id -u "$CONNECTOR_USER")" --regid "$(id -g "$CONNECTOR_USER")" \
		--clear-groups curl --silent --show-error "${origin_ca_args[@]}" \
		-o /dev/null -w '%{http_code}' --max-time 10 \
		"https://$ORIGIN_ADDR:$ORIGIN_PORT/api/health" 2>/dev/null)
	case "$code" in
	000 | "") bad "console through the relay" "no response" ;;
	*) ok "console through the relay" "HTTP $code" ;;
	esac
fi

# 7. The optional cache is intentionally a separate plaintext loopback hop.
if [ "$CACHE" = enabled ]; then
	if id -u "$CACHE_USER" >/dev/null 2>&1; then
		cache_shell=$(getent passwd "$CACHE_USER" | cut -d: -f7)
		case "$cache_shell" in
		*/nologin | */false) ok "cache account" "$CACHE_USER ($cache_shell)" ;;
		*) bad "cache account" "$CACHE_USER has login shell $cache_shell" ;;
		esac
	else
		bad "cache account" "$CACHE_USER does not exist"
	fi

	check_file "cache binary" /usr/local/lib/pi-router-cache/routercache 755 root:root 1 || true
	check_file "cache configuration" /etc/pi-router-cache/cache.toml 640 "root:$CACHE_USER" || true
	check_file "cache origin CA" /etc/pi-router-cache/origin-ca.crt 644 root:root || true
	check_file "cache unit" /etc/systemd/system/pi-router-cache.service 644 root:root || true
	if [ "$CONNECTOR" = cloudflared ] && [ -f /etc/cloudflared/router-ca.crt ] && \
	   [ -f /etc/pi-router-cache/origin-ca.crt ]; then
		if cmp -s /etc/cloudflared/router-ca.crt /etc/pi-router-cache/origin-ca.crt; then
			ok "cache CA parity" "same CA as cloudflared"
		else
			bad "cache CA parity" "cache and cloudflared CA copies differ"
		fi
	fi
	if /usr/local/lib/pi-router-cache/routercache --version >/dev/null 2>&1; then
		ok "cache binary execution" "architecture and loader are usable"
	else
		bad "cache binary execution" "routercache --version failed"
	fi
	if grep -q '^IPAddressDeny=any$' /etc/systemd/system/pi-router-cache.service 2>/dev/null && \
	   grep -q '^IPAddressAllow=localhost$' /etc/systemd/system/pi-router-cache.service 2>/dev/null && \
	   grep -qx "User=$CACHE_USER" /etc/systemd/system/pi-router-cache.service 2>/dev/null && \
	   grep -qx 'ExecStart=/usr/local/lib/pi-router-cache/routercache --config /etc/pi-router-cache/cache.toml' /etc/systemd/system/pi-router-cache.service 2>/dev/null && \
	   grep -q '^CapabilityBoundingSet=$' /etc/systemd/system/pi-router-cache.service 2>/dev/null && \
	   grep -q '^ProtectSystem=strict$' /etc/systemd/system/pi-router-cache.service 2>/dev/null && \
	   grep -q '^MemorySwapMax=0$' /etc/systemd/system/pi-router-cache.service 2>/dev/null && \
	   grep -q '^CacheDirectoryMode=0700$' /etc/systemd/system/pi-router-cache.service 2>/dev/null; then
		ok "cache unit hardening" "loopback-only, capability-free, strict filesystem, no swap"
	else
		bad "cache unit hardening" "required sandbox directives are missing"
	fi

	if [ -x /usr/local/lib/pi-router-cache/routercache ] && \
	   [ -r /etc/pi-router-cache/cache.toml ]; then
		if /usr/local/lib/pi-router-cache/routercache \
			--config /etc/pi-router-cache/cache.toml --check-config >/dev/null 2>&1; then
			ok "cache config validation" "routercache --check-config"
		else
			bad "cache config validation" "generated configuration is invalid"
		fi
		if grep -qx "listen = \"127.0.0.1:$CACHE_PORT\"" /etc/pi-router-cache/cache.toml && \
		   grep -qx 'cache_dir = "/var/cache/pi-router-cache"' /etc/pi-router-cache/cache.toml && \
		   grep -qx "capacity_bytes = $CACHE_CAPACITY_BYTES" /etc/pi-router-cache/cache.toml && \
		   grep -qx "origin_url = \"https://127.0.0.1:$RELAY_PORT/api/browse/chunk/origin\"" /etc/pi-router-cache/cache.toml && \
		   grep -qx 'origin_ca_file = "/etc/pi-router-cache/origin-ca.crt"' /etc/pi-router-cache/cache.toml && \
		   grep -qx "origin_server_name = \"$ORIGIN_ADDR\"" /etc/pi-router-cache/cache.toml; then
			ok "cache fixed endpoints" "loopback cache and verified reverse-forward origin"
		else
			bad "cache fixed endpoints" "configuration does not match relay.env"
		fi
	fi

	if [ -e /etc/cloudflared/tunnel-token ] && ! command -v setpriv >/dev/null; then
		bad "cache token isolation" "setpriv is unavailable; cannot verify account access"
	elif [ -e /etc/cloudflared/tunnel-token ] && id -u "$CACHE_USER" >/dev/null 2>&1 && \
	     setpriv --reuid "$(id -u "$CACHE_USER")" --regid "$(id -g "$CACHE_USER")" \
		--init-groups test -r /etc/cloudflared/tunnel-token; then
		bad "cache token isolation" "$CACHE_USER can read the Cloudflare token"
	else
		ok "cache token isolation" "/etc/cloudflared is inaccessible to the cache unit"
	fi
	if [ -d /var/cache/pi-router-cache ]; then
		cache_dir_metadata=$(stat -c '%a %U:%G' /var/cache/pi-router-cache 2>/dev/null)
		if [ "$cache_dir_metadata" = "700 $CACHE_USER:$CACHE_USER" ]; then
			ok "cache storage mode" "$cache_dir_metadata"
		else
			bad "cache storage mode" "$cache_dir_metadata, expected 700 $CACHE_USER:$CACHE_USER"
		fi
	fi

	if systemctl is-enabled --quiet pi-router-cache.service; then
		ok "cache enabled" "pi-router-cache.service"
	else
		bad "cache enabled" "pi-router-cache.service is disabled"
	fi
	if systemctl is-active --quiet pi-router-cache.service; then
		ok "cache service" "active"
	else
		bad "cache service" "$(systemctl is-active pi-router-cache.service)"
	fi

	cache_listener=$(ss -Hltnp "sport = :$CACHE_PORT" 2>/dev/null)
	if [ -z "$cache_listener" ]; then
		bad "cache listener" "nothing is listening on 127.0.0.1:$CACHE_PORT"
	elif [[ $cache_listener != *"127.0.0.1:$CACHE_PORT"* ]] || \
	     [[ $cache_listener != *'"routercache"'* ]]; then
		bad "cache listener" "not routercache on only 127.0.0.1:$CACHE_PORT"
	else
		ok "cache listener" "routercache on 127.0.0.1:$CACHE_PORT"
	fi

	for endpoint in healthz readyz; do
		if response=$(curl --fail --silent --show-error --max-time 3 \
			"http://127.0.0.1:$CACHE_PORT/$endpoint" 2>/dev/null); then
			ok "cache $endpoint" "$response"
		else
			bad "cache $endpoint" "no successful response"
		fi
	done

	if [ -f /var/cache/pi-router-cache/index.json ] && command -v jq >/dev/null; then
		if cache_stats=$(jq -er '
			(.entries | length) as $entries |
			([.entries[].size] | add // 0) as $bytes |
			"\($entries) objects, \($bytes) bytes, access clock \(.clock)"
			' /var/cache/pi-router-cache/index.json 2>/dev/null); then
			ok "cache occupancy" "$cache_stats / $CACHE_CAPACITY_BYTES bytes"
		else
			bad "cache occupancy" "index.json is invalid"
		fi
	elif [ -d /var/cache/pi-router-cache ]; then
		cache_bytes=$(du -sb /var/cache/pi-router-cache 2>/dev/null | cut -f1)
		note "cache occupancy" "${cache_bytes:-unknown} bytes on disk (install jq for object stats)"
	else
		bad "cache storage" "/var/cache/pi-router-cache is missing"
	fi
elif systemctl is-active --quiet pi-router-cache.service 2>/dev/null; then
	note "cache" "running but CACHE=none; use the relay.env that enabled it"
fi

echo
if [ "$failures" = 0 ]; then
	printf '  %severything the relay host is responsible for is working%s\n\n' "$green" "$reset"
else
	printf '  %s%d checks failed%s\n\n' "$red" "$failures" "$reset"
	exit 1
fi
