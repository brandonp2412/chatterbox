# Chatterbox

Chatterbox moved from Facebook Messenger reverse engineering to a Matrix integration. It handles encrypted Marketplace replies through the shared Matrix MCP client on Nox.

Uses the existing mautrix-meta Facebook bridge and the **single** Matrix MCP encryption client on Nox. The standalone service is retired; a user unit cannot conflict with a system unit and sharing a device/store between processes loses key delivery.

## Deployment

- Keep the private seller configuration in `~/.config/marketplace-replies/config.json` (0600).
- Uses the existing Glass SSH alias `nox` (glass-admin, passwordless sudo). Handler files and tests run as brandon; no new sudoers policy is needed.
- Run `./deploy-marketplace-replies.sh` on Glass. It checks authorization, stages and tests the handler in the Matrix virtualenv, validates the private configuration and Glide socket, installs atomically, restarts the shared service, checks a new invocation and handler readiness, and restores the previous handler on activation failure. The private configuration and durable state are not overwritten.
- Set `MARKETPLACE_REPLIES_SCRIPT=/home/brandon/chatterbox/marketplace-replies.py` in `~/matrix-nio-mcp/.env` on Nox. The deploy script restarts the service; never launch a separate Matrix client.
- Inspect `journalctl -u matrix-nio-mcp.service` for Marketplace handler readiness, decryption, skipped events and confirmed sends. Never run a second sync client against this device/store, including the old standalone check.

## Safety

- Only post-start live events up to two minutes old; no history/backfill replies.
- Verified Marketplace Space child, reciprocal parent, Facebook bridge metadata and encrypted room required.
- Retry fresh encrypted events using the existing client and verified server key backup, without blocking live sync. New rooms get a short membership-propagation retry; timeline gaps do not discard the latest fresh inbound event.
- Audit historical envelopes for manual participation (excluding confirmed bot echoes); suppress on audit failure, and check newest inbound event immediately before sending.
- Local Glide chooses a safe reply or silence using the recent conversation, seller policy and optional exact listing-title prices in private config (keep these current). No regex intent matching or remote inference. Unknown prices never use buyer offers as asking prices. Exact bridge delivery/quick-response notices may be ignored only in a short same-sender burst; other intervening messages suppress replies. Rating notices are not reply candidates.
- The existing Glide worker and validated Unix-socket client must be installed on Nox. Inference failure, low confidence or expiry suppresses replies. No automatic commitments, invented item details or unsupported prices.
- Reply-intent-once, cooldown, durable dedup and at-most-once intents retained. No retries after uncertain sends. No message content or secrets logged by the reply handler.
- Runtime state: `~/.local/state/marketplace-replies/state.json`.
- Tests: `python -m unittest tests/test_marketplace_replies.py` in an environment with matrix-nio installed. Tests mock Matrix sends; no buyer is contacted.
