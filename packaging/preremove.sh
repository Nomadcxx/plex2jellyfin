#!/bin/sh
set -e
# dpkg passes "remove"; RPM passes 0 when the last installed copy is erased.
case "${1:-}" in
    remove|0)
        systemctl disable --now plex2jellyfin-web.service plex2jellyfin-daemon.service 2>/dev/null || true
        ;;
esac
