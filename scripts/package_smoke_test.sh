#!/usr/bin/env bash
set -euo pipefail

package=$(realpath -- "${1:?pass an amd64 Debian package}")
repo=$(cd -- "$(dirname -- "$0")/.." && pwd)

docker run --rm -i --network none \
    --mount "type=bind,source=$package,target=/audit/current.deb,readonly" \
    --mount "type=bind,source=$repo/scripts/upgrade-package.sh,target=/audit/upgrade-package.sh,readonly" \
    ubuntu:24.04 bash -s <<'CONTAINER'
set -euo pipefail
export XDG_CONFIG_HOME=/tmp/p2j-config
mkdir -p /tmp/stubs
export PATH=/tmp/stubs:$PATH
cat >/tmp/stubs/systemctl <<'STUB'
#!/bin/sh
set -eu
printf '%s\n' "$*" >> /tmp/systemctl.calls
case "$1" in --job-mode=*) shift ;; esac
operation=$1
shift
if [ "$operation" = is-active ] || [ "$operation" = disable ]; then
    [ "${1:-}" = --quiet ] || [ "${1:-}" = --now ] || exit 2
    shift
fi
case "$operation" in show|daemon-reload) exit 0 ;; esac
for unit in "$@"; do
    active="/tmp/$unit.active"
    enabled="/tmp/$unit.enabled"
    case "$operation" in
        is-active) [ -e "$active" ] || exit 3 ;;
        is-enabled) if [ -e "$enabled" ]; then echo enabled; else echo disabled; exit 1; fi ;;
        enable) touch "$enabled" ;;
        start) touch "$active" ;;
        stop) rm -f "$active" ;;
        disable) rm -f "$active" "$enabled" ;;
        try-restart) : ;;
        *) exit 2 ;;
    esac
done
STUB
chmod +x /tmp/stubs/systemctl
daemon=plex2jellyfin-daemon.service
web=plex2jellyfin-web.service

dpkg -i /audit/current.deb
plex2jellyfin version >/dev/null
plex2jellyfin config init
printf 'database fixture\n' >"$XDG_CONFIG_HOME/plex2jellyfin/media.db"
sha256sum "$XDG_CONFIG_HOME"/plex2jellyfin/{config.toml,media.db} >/tmp/p2j.sha
if grep -Eq '(^| )((try-)?restart|start|enable|disable|stop) ' /tmp/systemctl.calls; then
    echo "Fresh installation should leave both services stopped and disabled" >&2
    exit 1
fi

dpkg-deb -R /audit/current.deb /tmp/repack
sed -i 's/^Version: .*/Version: 9999.0~audit/' /tmp/repack/DEBIAN/control
dpkg-deb -Zgzip -z1 -b /tmp/repack /tmp/newer.deb >/dev/null
touch "/tmp/$daemon.active" "/tmp/$daemon.enabled"
: >/tmp/systemctl.calls
dpkg -i /tmp/newer.deb
grep -Fxq -- "--job-mode=ignore-dependencies try-restart $daemon $web" /tmp/systemctl.calls
if grep -Eq '^(stop|disable|enable|start) ' /tmp/systemctl.calls; then
    echo "Upgrade changed service state" >&2
    exit 1
fi
test -f "/tmp/$daemon.active"
test -f "/tmp/$daemon.enabled"
test ! -e "/tmp/$web.enabled"
test ! -e "/tmp/$web.active"
sha256sum -c /tmp/p2j.sha

dpkg -r plex2jellyfin
test ! -e "/tmp/$daemon.active"
test ! -e "/tmp/$daemon.enabled"
test ! -x /usr/bin/plex2jellyfin
sha256sum -c /tmp/p2j.sha

# Recreate the outgoing hook shipped in v0.1.14.
sed -i 's/^Version: .*/Version: 0.0.0~legacy/' /tmp/repack/DEBIAN/control
cat >/tmp/repack/DEBIAN/prerm <<'LEGACY'
#!/bin/sh
systemctl stop plex2jellyfin-web.service plex2jellyfin-daemon.service || true
systemctl disable --now plex2jellyfin-web.service plex2jellyfin-daemon.service || true
LEGACY
dpkg-deb -Zgzip -z1 -b /tmp/repack /tmp/legacy.deb >/dev/null
dpkg -i /tmp/legacy.deb
touch "/tmp/$daemon.active" "/tmp/$daemon.enabled"
: >/tmp/systemctl.calls
bash /audit/upgrade-package.sh /audit/current.deb
grep -Fqx "stop $web $daemon" /tmp/systemctl.calls
grep -Fqx "enable $daemon" /tmp/systemctl.calls
grep -Fqx -- "--job-mode=ignore-dependencies start $daemon" /tmp/systemctl.calls
test -f "/tmp/$daemon.active"
test -f "/tmp/$daemon.enabled"
test ! -e "/tmp/$web.enabled"
test ! -e "/tmp/$web.active"
sha256sum -c /tmp/p2j.sha
echo "Debian install, upgrade, removal and legacy upgrade passed"
CONTAINER
