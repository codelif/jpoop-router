#!/bin/sh
# Post-remove: tidy up, and on purge remove the data too.
set -e

if [ -d /run/systemd/system ]; then
	systemctl daemon-reload >/dev/null 2>&1 || true
fi

case "$1" in
purge)
	# Only on purge. A plain remove keeps credentials, traffic history, and
	# TLS material, because "remove" is routinely how an upgrade is staged and
	# destroying months of accounting for it would be indefensible.
	rm -rf /var/lib/pi-router
	rm -rf /var/backups/pi-router
	rm -rf /etc/pi-router
	rm -rf /usr/share/pi-router

	if getent passwd pi-router-web >/dev/null 2>&1; then
		deluser --system pi-router-web >/dev/null 2>&1 || true
	fi
	;;
esac

exit 0
