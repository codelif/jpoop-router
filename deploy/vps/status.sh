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

if [ -t 1 ]; then
	green=$'\e[32m'; red=$'\e[31m'; yellow=$'\e[33m'; dim=$'\e[2m'; reset=$'\e[0m'
else
	green=''; red=''; yellow=''; dim=''; reset=''
fi

failures=0

ok()   { printf '  %s✓%s %-28s %s\n' "$green" "$reset" "$1" "${2:-}"; }
bad()  { printf '  %s✗%s %-28s %s\n' "$red" "$reset" "$1" "${2:-}"; failures=$((failures + 1)); }
note() { printf '  %s·%s %-28s %s\n' "$yellow" "$reset" "$1" "${2:-}"; }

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
	code=$(curl -sk -o /dev/null -w '%{http_code}' --max-time 8 \
		"https://127.0.0.1:$RELAY_PORT/api/health" 2>/dev/null)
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
		--clear-groups curl -sk -o /dev/null -w '%{http_code}' --max-time 10 \
		"https://$ORIGIN_ADDR:$ORIGIN_PORT/api/health" 2>/dev/null)
	case "$code" in
	000 | "") bad "console through the relay" "no response" ;;
	*) ok "console through the relay" "HTTP $code" ;;
	esac
fi

echo
if [ "$failures" = 0 ]; then
	printf '  %severything the relay host is responsible for is working%s\n\n' "$green" "$reset"
else
	printf '  %s%d checks failed%s\n\n' "$red" "$failures" "$reset"
	exit 1
fi
