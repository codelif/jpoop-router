#!/usr/bin/env bash
#
# Run the router locally against a scratch database.
#
# Everything that needs root — nftables, firmware, unit control — will fail and
# be logged, which is expected: this exists to work on the console and the API,
# not to route traffic.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DEV="${PI_ROUTER_DEV_DIR:-$ROOT/.dev}"
PORT="${PI_ROUTER_DEV_PORT:-8443}"

mkdir -p "$DEV"/{etc,state,run,backup}

if [[ ! -f "$DEV/etc/tls.crt" ]]; then
	echo "==> Generating a development certificate"
	openssl req -x509 -newkey rsa:2048 -nodes \
		-keyout "$DEV/etc/tls.key" -out "$DEV/etc/tls.crt" -days 365 \
		-subj "/CN=localhost" \
		-addext "subjectAltName=DNS:localhost,IP:127.0.0.1" 2>/dev/null
fi

if [[ ! -f "$DEV/etc/secrets.toml" ]]; then
	cat > "$DEV/etc/secrets.toml" <<'EOF'
[uplink]
"ap".key = "development-placeholder-key"

[xray]
uuid = "00000000-0000-0000-0000-000000000000"
EOF
	chmod 600 "$DEV/etc/secrets.toml"
fi

if [[ ! -f "$DEV/etc/router.toml" ]]; then
	cat > "$DEV/etc/router.toml" <<EOF
version = 1

[router]
hostname = "dev"
site = "development"

[downstream]
interface = "lo"
cidr = "192.168.50.1/24"
lease_file = "$DEV/state/leases"

[uplink]
interface = "lo"

[[uplink.profile]]
name = "ap"
ssid = "development"
security = "wep"
secret_ref = "uplink.ap.key"

[captive]
driver = "none"
probe_interval = "60s"

[egress]
mode = "native"
expected_ip = "203.0.113.10"

[egress.xray]
server = "tunnel.invalid"
secret_ref = "xray.uuid"

[web]
listen = "127.0.0.1:$PORT"
cert = "$DEV/etc/tls.crt"
key = "$DEV/etc/tls.key"

# The file browser against a fixed in-memory tree, so "/" works with no SMB
# server on the network — including the folder that always denies, which is
# otherwise awkward to arrange deliberately and impossible to arrange
# off-campus. The user-authenticated host takes the password "devpassword".
[fileserver]
enabled = true
driver = "memory"
default = "fileserver2"
account = "dev-account"

[[fileserver.host]]
id = "fileserver2"
label = "fileserver2"
auth = "router"
# Mirrors the campus host: most of the share list refuses this account, so the
# root shows the few that work and offers the rest behind a control. Without
# this the "show every share" path is unreachable off-router.
featured_shares = ["Coursework", "Software", "Scratch"]

[[fileserver.host]]
id = "fileserver"
label = "fileserver"
auth = "user"

[paths]
state_dir = "$DEV/state"
backup_dir = "$DEV/backup"
runtime_dir = "$DEV/run"
secret_key = "$DEV/etc/secret.key"
secrets = "$DEV/etc/secrets.toml"
EOF
	touch "$DEV/state/leases"
fi

echo "==> Building"
(cd "$ROOT" && make --no-print-directory build-host)

cleanup() {
	[[ -n "${DAEMON_PID:-}" ]] && kill "$DAEMON_PID" 2>/dev/null || true
	[[ -n "${WEB_PID:-}" ]] && kill "$WEB_PID" 2>/dev/null || true
}
trap cleanup EXIT INT TERM

echo "==> Starting routerd"
"$ROOT/build/routerd" --config "$DEV/etc/router.toml" \
	--console-user "$(id -un)" --log-level debug &
DAEMON_PID=$!

sleep 2

echo "==> Starting routerweb"
"$ROOT/build/routerweb" --config "$DEV/etc/router.toml" --log-level debug &
WEB_PID=$!

cat <<EOF

==> File browser: https://127.0.0.1:$PORT/
    Serving a fixed development tree. "Coursework/Faculty-only" always
    denies; the "fileserver" host takes any username with "devpassword".

==> Dashboard:    https://127.0.0.1:$PORT/admin
    The initial password is printed in the routerd output above.
    Rebuild both pages with:  cd web/ui && npm run build

    Ctrl-C to stop.

EOF

wait
