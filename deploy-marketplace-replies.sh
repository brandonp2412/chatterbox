#!/usr/bin/env bash
set -euo pipefail
repo="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
target=${CHATTERBOX_DEPLOY_HOST:?Set CHATTERBOX_DEPLOY_HOST to the configured SSH host alias.}
service_user=${CHATTERBOX_SERVICE_USER:-chatterbox}
if [[ ! "$service_user" =~ ^[a-z_][a-z0-9_-]*$ ]]; then
    echo 'CHATTERBOX_SERVICE_USER must be a valid Unix account name.' >&2
    exit 2
fi
if [[ $# != 0 ]]; then
    printf 'Usage: %s\n' "$0" >&2
    exit 2
fi
ssh -o BatchMode=yes "$target" "sudo -n -l /usr/bin/systemctl restart chatterbox.service >/dev/null && sudo -n -u '$service_user' -H true"
stage=$(ssh -o BatchMode=yes "$target" 'mktemp -d /tmp/chatterbox-deploy.XXXXXXXX')
trap 'ssh -o BatchMode=yes "$target" "sudo -n /usr/bin/rm -rf -- $stage" >/dev/null 2>&1 || true' EXIT
rsync -a --exclude=__pycache__ "$repo/marketplace-replies.py" "$repo/matrix_support.py" "$repo/tests" "$target:$stage/"
ssh -o BatchMode=yes "$target" "sudo -n /usr/bin/chown -R '$service_user:$service_user' '$stage'"
ssh -o BatchMode=yes "$target" "bash -s -- '$stage' '$service_user'" < "$repo/deploy-remote.sh"
