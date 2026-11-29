#!/usr/bin/env bash
set -euo pipefail
repo="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
target="brandon@nox"
ssh "$target" 'mkdir -p "$HOME/scripts/messaging" "$HOME/.config/systemd/user"'
rsync -a --chmod=F755 "$repo/messaging/marketplace-replies.py" "$target:~/scripts/messaging/"
ssh "$target" 'systemctl --user disable --now chatterbox.service >/dev/null 2>&1 || :; systemctl --user disable --now marketplace-replies.service >/dev/null 2>&1 || :'

rsync -a --chmod=F644 "$repo/systemd/nox/marketplace-replies.service" "$target:~/.config/systemd/user/"
ssh "$target" 'systemctl --user daemon-reload'

printf '%s\n' 'Marketplace handler deployed. Restart the system matrix-nio-mcp.service to load it (never start the old standalone unit).'
