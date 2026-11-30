#!/usr/bin/env bash
set -euo pipefail
stage="$1"
service=matrix-nio-mcp.service
owner_home=/home/brandon
owner() { sudo -n -u brandon -H "$@"; }
handler="$owner_home/chatterbox/marketplace-replies.py"
python="$owner_home/matrix-nio-mcp/.venv/bin/python"
config="$owner_home/.config/marketplace-replies/config.json"
state="$owner_home/.local/state/marketplace-replies"
# Serialize deployments without starting a second Matrix client.
owner mkdir -p "$state"
exec 9>"$HOME/.chatterbox-deploy.lock"
flock -n 9 || { echo 'Another Chatterbox deployment is running.' >&2; exit 1; }
sudo -n -l /usr/bin/systemctl restart matrix-nio-mcp.service >/dev/null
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
backup=$(owner mktemp "$state/handler-backup.XXXXXXXX")
owner cp -p -- "$handler" "$backup"
previous=$(systemctl show "$service" -p InvocationID --value)
ready() {
    local invocation
    for ((i=0; i<30; i++)); do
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
owner install -m 0755 "$stage/marketplace-replies.py" "$handler.new"
owner mv -f -- "$handler.new" "$handler"
if sudo -n /usr/bin/systemctl restart matrix-nio-mcp.service && ready "$previous"; then
    owner sha256sum "$handler"
    printf 'Chatterbox deployed and activated. Backup: %s\n' "$backup"
else
    echo 'Activation failed; restoring previous handler.' >&2
    failed=$(systemctl show "$service" -p InvocationID --value)
    owner cp -p -- "$backup" "$handler.new"
    owner mv -f -- "$handler.new" "$handler"
    if ! sudo -n /usr/bin/systemctl restart matrix-nio-mcp.service || ! ready "$failed"; then
        echo 'Rollback readiness failed; inspect matrix-nio-mcp.service.' >&2
    fi
    exit 1
fi
