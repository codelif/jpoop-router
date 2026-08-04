#!/usr/bin/env bash

# Refuse an in-place identity change. Existing cache paths may belong to the
# old service user, and rollback must be able to restart that unchanged unit.
check_cache_service_user() {
	local unit=$1 requested=$2
	local users=()
	[ -f "$unit" ] || return 0
	if command -v systemctl >/dev/null 2>&1; then
		mapfile -t users < <(systemctl cat --no-pager pi-router-cache.service 2>/dev/null | awk -F= '/^[[:space:]]*User[[:space:]]*=/ {
			value=$2; gsub(/^[[:space:]]+|[[:space:]]+$/, "", value); print value
		}')
	fi
	if [ "${#users[@]}" -eq 0 ]; then
		mapfile -t users < <(awk -F= '/^[[:space:]]*User[[:space:]]*=/ {
		value=$2; gsub(/^[[:space:]]+|[[:space:]]+$/, "", value); print value
		}' "$unit")
	fi
	[ "${#users[@]}" -gt 0 ] && [ -n "${users[-1]}" ] && [ "${users[-1]}" = "$requested" ]
}
