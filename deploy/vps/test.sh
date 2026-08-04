#!/usr/bin/env bash
# Rootless syntax and deployment-template invariants.
set -euo pipefail

here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)

bash -n "$here/install.sh" "$here/status.sh" "$here/uninstall.sh" \
	"$here/cache-user-guard.sh" "$0"
# shellcheck source=cache-user-guard.sh
. "$here/cache-user-guard.sh"

assert_line() {
	local line=$1 file=$2
	grep -Fqx -- "$line" "$file" || {
		printf 'missing line in %s: %s\n' "$file" "$line" >&2
		exit 1
	}
}

assert_text() {
	local text=$1 file=$2
	grep -Fq -- "$text" "$file" || {
		printf 'missing text in %s: %s\n' "$file" "$text" >&2
		exit 1
	}
}

unit=$here/templates/pi-router-cache.service
assert_line 'ExecStart=/usr/local/lib/pi-router-cache/routercache --config /etc/pi-router-cache/cache.toml' "$unit"
assert_line 'CacheDirectoryMode=0700' "$unit"
assert_line 'ProtectSystem=strict' "$unit"
assert_line 'CapabilityBoundingSet=' "$unit"
assert_line 'AmbientCapabilities=' "$unit"
assert_line 'IPAddressDeny=any' "$unit"
assert_line 'IPAddressAllow=localhost' "$unit"
assert_line 'MemorySwapMax=0' "$unit"
assert_line 'TasksMax=64' "$unit"

assert_line 'CACHE=none' "$here/relay.example.env"
assert_text 'listen = "127.0.0.1:$CACHE_PORT"' "$here/install.sh"
assert_text 'capacity_bytes = $CACHE_CAPACITY_BYTES' "$here/install.sh"
assert_text 'origin_url = "https://127.0.0.1:$RELAY_PORT/api/browse/chunk/origin"' "$here/install.sh"
assert_text 'origin_server_name = "$ORIGIN_ADDR"' "$here/install.sh"
assert_text 'rollback_cache' "$here/install.sh"
assert_text 'CACHE_PATH_RULE_REMOVED' "$here/uninstall.sh"

guard_dir=$(mktemp -d)
trap 'rm -rf -- "$guard_dir"' EXIT
printf '[Service]\nUser=old-cache\n' >"$guard_dir/cache.service"
check_cache_service_user "$guard_dir/cache.service" old-cache || {
	printf 'cache user guard rejected the installed service user\n' >&2
	exit 1
}
if check_cache_service_user "$guard_dir/cache.service" new-cache; then
	printf 'cache user guard allowed an in-place user change\n' >&2
	exit 1
fi

if grep -Eq 'curl[^[:cntrl:]]* (-[A-Za-z]*k[A-Za-z]*|--insecure)( |$)' \
	"$here/install.sh" "$here/status.sh"; then
	printf 'insecure curl option found\n' >&2
	exit 1
fi

printf 'deploy/vps checks passed\n'
