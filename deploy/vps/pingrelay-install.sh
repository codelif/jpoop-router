#!/usr/bin/env bash
#
# Install the ping relay helper: pingrelay-install.sh BINARY [PORT]
#
# The router reaches it through its tunnel at 127.0.0.1:PORT on this host,
# which must match egress.xray.ping_relay in the router's site.toml. The
# tunnel's server must be allowed to dial this host's loopback.
set -euo pipefail

binary=$(realpath "${1:?usage: pingrelay-install.sh BINARY [PORT]}")
port=${2:-24445}
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
template=$here/pi-router-pingrelay.service
[ -f "$template" ] || template=$here/templates/pi-router-pingrelay.service

[ "$(id -u)" = 0 ] || { echo "run as root" >&2; exit 1; }
[[ $port =~ ^[0-9]+$ ]] && [ "$port" -ge 1 ] && [ "$port" -le 65535 ] || { echo "bad port $port" >&2; exit 1; }
"$binary" -h >/dev/null 2>&1 || [ $? -eq 2 ] || { echo "$binary does not run on this host" >&2; exit 1; }

install -D -m 0755 "$binary" /usr/local/lib/pi-router-pingrelay/pingrelay
sed "s|@PORT@|$port|g" "$template" > /etc/systemd/system/pi-router-pingrelay.service
systemctl daemon-reload
systemctl enable pi-router-pingrelay.service >/dev/null
systemctl restart pi-router-pingrelay.service

for _ in $(seq 1 20); do
	if ss -tln "sport = :$port" | grep -q "127.0.0.1:$port"; then
		echo "pi-router-pingrelay is listening on 127.0.0.1:$port"
		exit 0
	fi
	sleep 0.25
done
systemctl --no-pager status pi-router-pingrelay.service || true
exit 1
