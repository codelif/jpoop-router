#!/bin/sh
# Post-install: create the console account, prepare state, and start services.
#
# Written to be safe on both a first install and an upgrade, because dpkg runs
# it for both and there is no reliable way to reconstruct which one happened
# once something has already been created.
set -e

SERVICES="routerd.service routerweb.service"

systemd_available() {
	[ -d /run/systemd/system ]
}

# --- accounts and directories ----------------------------------------------

if command -v systemd-sysusers >/dev/null 2>&1; then
	systemd-sysusers /usr/lib/sysusers.d/pi-router.conf || true
else
	# A system without systemd-sysusers still needs these accounts, or the
	# control socket has no uid to authorise and the console cannot connect.
	getent group pi-router >/dev/null 2>&1 || \
		addgroup --system pi-router >/dev/null 2>&1 || true
	for account in pi-router-web pi-router-relay; do
		if ! getent passwd "$account" >/dev/null 2>&1; then
			adduser --system --no-create-home --group \
				--home /nonexistent --shell /usr/sbin/nologin \
				"$account" >/dev/null 2>&1 || true
		fi
		adduser "$account" pi-router >/dev/null 2>&1 || true
	done
fi

if command -v systemd-tmpfiles >/dev/null 2>&1; then
	systemd-tmpfiles --create /usr/lib/tmpfiles.d/pi-router.conf || true
fi

# These hold captive credentials and traffic history; tighten them even if
# tmpfiles did not run.
for directory in /var/lib/pi-router /var/backups/pi-router /etc/pi-router; do
	[ -d "$directory" ] || mkdir -p "$directory"
	chmod 0700 "$directory"
	chown root:root "$directory"
done

# Both processes read the configuration: the console needs its listener,
# certificate, and the socket path before it can ask the daemon anything. That
# is safe precisely because this file holds no secrets — every credential is a
# secret_ref naming an entry in secrets.toml, which stays root-only below.
if [ -f /etc/pi-router/router.toml ]; then
	chmod 0640 /etc/pi-router/router.toml
	if getent group pi-router >/dev/null 2>&1; then
		chown root:pi-router /etc/pi-router/router.toml
	else
		chown root:root /etc/pi-router/router.toml
	fi
fi
if [ -f /etc/pi-router/secrets.toml ]; then
	chmod 0600 /etc/pi-router/secrets.toml
	chown root:root /etc/pi-router/secrets.toml
fi

# The relay's key, if remote access is configured. Its account must be able to
# read the key and nothing else in this directory; the traversal permission is
# granted with the console's below.
if [ -f /etc/pi-router/relay_ed25519 ] && \
   getent group pi-router-relay >/dev/null 2>&1; then
	chown root:pi-router-relay /etc/pi-router/relay_ed25519 || true
	chmod 0640 /etc/pi-router/relay_ed25519 || true
fi
if [ -f /etc/pi-router/relay_known_hosts ]; then
	chmod 0644 /etc/pi-router/relay_known_hosts || true
fi

# --- TLS -------------------------------------------------------------------

# Generate a self-signed certificate if none exists, so a fresh install serves
# the console immediately rather than failing to start. An operator who wants
# a private CA replaces these two files.
if [ ! -f /etc/pi-router/tls.crt ] && command -v openssl >/dev/null 2>&1; then
	listen=$(sed -n 's/^[[:space:]]*listen[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' \
		/etc/pi-router/router.toml 2>/dev/null | head -1)
	host=${listen%:*}
	[ -n "$host" ] || host=$(hostname -I 2>/dev/null | awk '{print $1}')
	[ -n "$host" ] || host=127.0.0.1

	openssl req -x509 -newkey rsa:2048 -nodes \
		-keyout /etc/pi-router/tls.key \
		-out /etc/pi-router/tls.crt \
		-days 3650 \
		-subj "/CN=$(hostname)" \
		-addext "subjectAltName=IP:${host},DNS:$(hostname)" \
		>/dev/null 2>&1 || true

	if [ -f /etc/pi-router/tls.key ]; then
		chmod 0640 /etc/pi-router/tls.key
		chown root:pi-router-web /etc/pi-router/tls.key 2>/dev/null || \
			chmod 0644 /etc/pi-router/tls.key
		chmod 0644 /etc/pi-router/tls.crt
		echo "pi-router: generated a self-signed certificate for the console."
	fi
fi

# The console reads the certificate and key but nothing else in /etc/pi-router.
if [ -f /etc/pi-router/tls.key ] && getent group pi-router-web >/dev/null 2>&1; then
	chown root:pi-router-web /etc/pi-router/tls.key || true
	chmod 0640 /etc/pi-router/tls.key || true
fi

# Chunk capabilities use a key separate from TLS. Keeping it stable lets the
# VPS cache refresh trust after a service restart without sharing private key
# material with that host.
if [ ! -f /etc/pi-router/chunk_signing_key.pem ] && command -v openssl >/dev/null 2>&1; then
	openssl genpkey -algorithm ED25519 \
		-out /etc/pi-router/chunk_signing_key.pem >/dev/null 2>&1 || true
fi
if [ -f /etc/pi-router/chunk_signing_key.pem ] && getent group pi-router-web >/dev/null 2>&1; then
	chown root:pi-router-web /etc/pi-router/chunk_signing_key.pem || true
	chmod 0640 /etc/pi-router/chunk_signing_key.pem || true
fi

# The directory must be traversable for either account to open the one file it
# has been granted. 0710 rather than 0711: traversal is a group privilege, so
# an unrelated local account cannot even probe for names in here.
if getent group pi-router >/dev/null 2>&1; then
	chown root:pi-router /etc/pi-router || true
	chmod 0710 /etc/pi-router || true
fi

# --- sshd ------------------------------------------------------------------

# The drop-in is inert until sshd re-reads its configuration, and sshd is how
# this machine is reached — so it is validated first and the reload is never
# allowed to fail the install. A router that rejects a package because its own
# ssh configuration is unhappy is a router someone has to walk to.
#
# Reload, not restart: reload leaves established sessions alone, including the
# one whoever is running this deploy is sitting in.
if [ -f /etc/ssh/sshd_config.d/60-pi-router.conf ] && systemd_available; then
	if command -v sshd >/dev/null 2>&1 && sshd -t 2>/dev/null; then
		systemctl reload ssh >/dev/null 2>&1 || \
			systemctl reload sshd >/dev/null 2>&1 || true
	else
		echo "pi-router: sshd rejected its configuration; leaving it unreloaded." >&2
	fi
fi

# --- services --------------------------------------------------------------

if systemd_available; then
	systemctl daemon-reload || true

	# Enable on first install only. An upgrade must not re-enable services an
	# operator deliberately disabled.
	if [ ! -e /var/lib/pi-router/.installed ]; then
		systemctl enable $SERVICES >/dev/null 2>&1 || true
		: > /var/lib/pi-router/.installed
		chmod 0600 /var/lib/pi-router/.installed
	fi

	# Restart rather than start: on an upgrade the old binaries are running.
	for service in $SERVICES; do
		if systemctl is-enabled "$service" >/dev/null 2>&1; then
			systemctl restart "$service" >/dev/null 2>&1 || true
		fi
	done
fi

# --- first-run guidance ----------------------------------------------------

if ! grep -q '^[[:space:]]*expected_ip' /etc/pi-router/router.toml 2>/dev/null || \
   grep -q 'tunnel.example.net' /etc/pi-router/router.toml 2>/dev/null; then
	cat <<'GUIDE'

pi-router is installed but still holds the example configuration.

  1. Edit /etc/pi-router/router.toml for this site.
  2. Create /etc/pi-router/secrets.toml (mode 0600) with the referenced secrets.
  3. Validate:  sudo routerctl check
  4. Apply:     sudo routerctl converge
  5. Sign in:   the initial password is in `journalctl -u routerd`.

GUIDE
fi

exit 0
