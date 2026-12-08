#!/usr/bin/env bash
set -euo pipefail
stage="$1"
service=chatterbox.service
owner_home=/home/brandon
owner() { sudo -n -u brandon -H "$@"; }
handler="$owner_home/chatterbox/marketplace-replies.py"
python="$owner_home/chatterbox/.venv/bin/python"
config="$owner_home/.config/marketplace-replies/config.json"
state="$owner_home/.local/state/marketplace-replies"
# Serialize deployments; only one process may use the Chatterbox key store.
owner mkdir -p "$state"
exec 9>"$HOME/.chatterbox-deploy.lock"
flock -w 30 9 || { echo 'Another Chatterbox deployment is running.' >&2; exit 1; }
sudo -n -l /usr/bin/systemctl restart chatterbox.service >/dev/null
if owner test -e "$state/one-shot-reply.json"; then
    echo 'Pending one-shot reply; refusing to restart.' >&2
    exit 1
fi
owner "$python" -m unittest discover -s "$stage/tests"
owner "$python" - "$stage/marketplace-replies.py" "$config" <<'PYTHON'
import importlib.util
import sys
from pathlib import Path
spec = importlib.util.spec_from_file_location("candidate_handler", sys.argv[1])
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)
module.load_config(Path(sys.argv[2]))
PYTHON
owner test -S "/run/user/$(id -u brandon)/glide-decision/worker.sock"
owner test -f "$handler"
support="$owner_home/chatterbox/matrix_support.py"
owner test -r /var/lib/chatterbox-listings/listings.json
backup=$(owner mktemp "$state/handler-backup.XXXXXXXX")
owner cp -p -- "$handler" "$backup"
owner cp -p -- "$support" "$backup.support"
previous=$(systemctl show "$service" -p InvocationID --value)
ready() {
    local invocation
    for ((i=0; i<180; i++)); do
        invocation=$(systemctl show "$service" -p InvocationID --value)
        if [[ -n "$invocation" && "$invocation" != "$1" ]] &&
           systemctl is-active --quiet "$service" &&
           sudo -n journalctl "_SYSTEMD_INVOCATION_ID=$invocation" --no-pager -o cat |
              grep -F 'Marketplace live event handler ready; sending' >/dev/null; then
            printf 'Ready: %s (invocation %s)\n' "$service" "$invocation"
            return 0
        fi
        sleep 2
    done
    return 1
}
owner install -m 0644 "$stage/matrix_support.py" "$support"
owner install -m 0755 "$stage/marketplace-replies.py" "$handler.new"
owner mv -f -- "$handler.new" "$handler"
if sudo -n /usr/bin/systemctl restart chatterbox.service && ready "$previous"; then
    owner mkdir -p "$owner_home/.local/bin"
    owner /usr/bin/python -c 'import pathlib,os; p=pathlib.Path.home()/".local/bin/chatterbox"; t=p.with_name(".chatterbox.new"); t.write_text("#!/bin/sh\nexec /home/brandon/chatterbox/.venv/bin/python /home/brandon/chatterbox/marketplace-replies.py \"$@\"\n"); t.chmod(0o755); os.replace(t,p)'
    owner sha256sum "$handler"
    printf 'Chatterbox deployed and activated. Backup: %s\n' "$backup"
else
    echo 'Activation failed; restoring previous handler.' >&2
    failed=$(systemctl show "$service" -p InvocationID --value)
    owner cp -p -- "$backup.support" "$support"
    owner cp -p -- "$backup" "$handler.new"
    owner mv -f -- "$handler.new" "$handler"
    if ! sudo -n /usr/bin/systemctl restart chatterbox.service || ! ready "$failed"; then
        echo 'Rollback readiness failed; inspect chatterbox.service.' >&2
    fi
    exit 1
fi


# Retire the obsolete browser refresh on Nox.
user_systemctl() { owner env XDG_RUNTIME_DIR="/run/user/$(id -u brandon)" systemctl --user "$@"; }
user_systemctl disable --now chatterbox-listings.timer 2>/dev/null || true
owner rm -f "$owner_home/.config/systemd/user/chatterbox-listings.service" "$owner_home/.config/systemd/user/chatterbox-listings.timer" "$owner_home/chatterbox/sync-listings.cjs"
user_systemctl daemon-reload
