#!/bin/sh
# Pre-remove: stop the services before the binaries disappear.
set -e

# dpkg runs this script for an upgrade as well as a removal, with the reason
# as $1. That distinction is the whole file: on an upgrade the package is not
# going away, and disabling the services here left every deployment with a
# router whose daemons were stopped and would not come back at boot — because
# postinst only enables on a first install, deliberately, so that it cannot
# re-enable something an operator turned off.
#
# The symptom was a deploy that installed cleanly and left the router dead.
case "$1" in
upgrade | deconfigure | failed-upgrade)
	# postinst restarts them a moment later.
	exit 0
	;;
esac

if [ -d /run/systemd/system ]; then
	# The console first: stopping the daemon underneath a running console
	# would leave it serving errors for the few seconds in between.
	systemctl stop routerweb.service >/dev/null 2>&1 || true
	systemctl stop routerd.service >/dev/null 2>&1 || true
	systemctl disable routerweb.service routerd.service >/dev/null 2>&1 || true

	# If a firmware change is still awaiting confirmation, its rollback timer
	# must not survive the package that knows how to act on it.
	systemctl disable pi-router-firmware-rollback.timer >/dev/null 2>&1 || true
fi

# Removing the package does NOT revert managed firmware. Doing so silently
# would reboot the router during an apt transaction; the operator reverts
# deliberately with `routerctl firmware revert` beforehand.
if [ -f /var/lib/pi-router/firmware-pending ]; then
	cat <<'WARNING' >&2

pi-router: a wireless firmware change is still awaiting confirmation, and its
automatic rollback has now been disabled along with the package.

If the router reboots and the replacement firmware does not work, the uplink
will not come back on its own. Restore the distribution's firmware first:

    sudo dpkg-divert --list | grep firmware
    sudo dpkg-divert --remove --rename <path>

WARNING
fi

exit 0
