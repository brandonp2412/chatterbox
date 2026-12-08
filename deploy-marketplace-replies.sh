#!/usr/bin/env bash
set -euo pipefail
repo="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# Use Glass's configured glass-admin SSH identity, not brandon@nox.
target=nox
if [[ $# != 0 ]]; then
    printf 'Usage: %s\n' "$0" >&2
    exit 2
fi
ssh -o BatchMode=yes "$target" 'sudo -n -l /usr/bin/systemctl restart chatterbox.service >/dev/null && sudo -n -u brandon -H true'
stage=$(ssh -o BatchMode=yes "$target" 'mktemp -d /tmp/chatterbox-deploy.XXXXXXXX')
trap 'ssh -o BatchMode=yes "$target" "sudo -n /usr/bin/rm -rf -- $stage" >/dev/null 2>&1 || true' EXIT
rsync -a --exclude=__pycache__ "$repo/marketplace-replies.py" "$repo/matrix_support.py" "$repo/tests" "$target:$stage/"
ssh -o BatchMode=yes "$target" "sudo -n /usr/bin/chown -R brandon:brandon $stage"
ssh -o BatchMode=yes "$target" "bash -s -- $stage" < "$repo/deploy-remote.sh"

# Retire the old Glass-only timer; listing synchronization runs on Nox.
systemctl --user disable --now chatterbox-listings.timer 2>/dev/null || true
rm -f "$HOME/.config/systemd/user/chatterbox-listings.service" "$HOME/.config/systemd/user/chatterbox-listings.timer"
systemctl --user daemon-reload
