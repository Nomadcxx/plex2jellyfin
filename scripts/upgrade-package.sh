#!/usr/bin/env bash
# Preserve service state across the removal hook in older packages.
set -euo pipefail

if [[ $# != 1 || $EUID != 0 ]]; then
    echo "Usage: sudo $0 /path/to/plex2jellyfin.deb-or-rpm" >&2
    exit 2
fi
package=$(realpath -- "$1")
case "$package" in
    *.deb)
        name=$(dpkg-deb -f "$package" Package)
        install=(dpkg -i "$package")
        ;;
    *.rpm)
        name=$(rpm -qp --queryformat '%{NAME}' "$package")
        install=(rpm -U "$package")
        ;;
    *)
        echo "Select a Debian or RPM package." >&2
        exit 2
        ;;
esac
if [[ "$name" != plex2jellyfin ]]; then
    echo "Expected a plex2jellyfin package." >&2
    exit 2
fi

if ! systemctl show --property=Version >/dev/null 2>&1; then
    exec "${install[@]}"
fi

units=(plex2jellyfin-daemon.service plex2jellyfin-web.service)
declare -A enabled active
for unit in "${units[@]}"; do
    enabled[$unit]=$(systemctl is-enabled "$unit" 2>/dev/null || true)
    if systemctl is-active --quiet "$unit"; then
        active[$unit]=1
    fi
done

restore() {
    local result=$? unit current
    trap - EXIT
    for unit in "${units[@]}"; do
        current=$(systemctl is-enabled "$unit" 2>/dev/null || true)
        case "${enabled[$unit]}:$current" in
            enabled:enabled|enabled-runtime:enabled-runtime) ;;
            enabled:*) systemctl enable "$unit" || result=1 ;;
            enabled-runtime:*) systemctl enable --runtime "$unit" || result=1 ;;
        esac
        if [[ ${active[$unit]:-0} == 1 ]] && ! systemctl is-active --quiet "$unit"; then
            systemctl --job-mode=ignore-dependencies start "$unit" || result=1
        fi
    done
    exit "$result"
}
trap restore EXIT
"${install[@]}"
