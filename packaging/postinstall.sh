#!/bin/sh
set -e
if systemctl daemon-reload 2>/dev/null; then
    # dpkg passes the previous version on upgrade; RPM passes the package count.
    case "${1:-}:${2:-}" in
        configure:?*|[2-9]:*|[1-9][0-9]*:*)
            systemctl --job-mode=ignore-dependencies try-restart plex2jellyfin-daemon.service plex2jellyfin-web.service
            exit 0
            ;;
    esac
fi
cat <<'EOF'
For first-time setup, run sudo plex2jellyfin-installer or configure by hand:
  1. As your normal user:  plex2jellyfin config init
  2. Edit ~/.config/plex2jellyfin/config.toml (watch paths, libraries, *arr keys)
  3. Verify:               plex2jellyfin config test
  4. Point the services at your user's config:
       sudo systemctl edit plex2jellyfin-daemon
       sudo systemctl edit plex2jellyfin-web
     and add to each:
       [Service]
       Environment=SUDO_USER=<your username>
  5. sudo systemctl enable --now plex2jellyfin-daemon plex2jellyfin-web
EOF
