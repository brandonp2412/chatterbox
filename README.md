# Chatterbox

Chatterbox moved from Facebook Messenger reverse engineering to a Matrix integration. The Marketplace replies handler was moved here from the scripts repository.

Uses the existing mautrix-meta Facebook bridge and the **single** Matrix MCP encryption client on Nox. The standalone service is retired; a user unit cannot conflict with a system unit and sharing a device/store between processes loses key delivery.

## Deployment

- Keep the private rules in `~/.config/marketplace-replies/config.json` (0600).
- Run `deploy-marketplace-replies.sh` on Glass; the system Matrix MCP must have `MARKETPLACE_REPLIES_SCRIPT=/home/brandon/scripts/messaging/marketplace-replies.py` in its environment. Restart the system Matrix MCP service after deployment.
- Inspect `journalctl -u matrix-nio-mcp.service` for Marketplace handler readiness, decryption, skipped events and confirmed sends. Never run a second sync client against this device/store, including the old standalone check.

## Safety

- Only post-start live events up to two minutes old; no history/backfill replies.
- Verified Marketplace Space child, reciprocal parent, Facebook bridge metadata and encrypted room required.
- Retry fresh encrypted events using the existing client and verified server key backup, without blocking live sync. New rooms get a short membership-propagation retry; timeline gaps do not discard the latest fresh inbound event.
- Audit historical envelopes for manual participation (excluding confirmed bot echoes); suppress on audit failure, and check newest inbound event immediately before sending.
- Bare numeric offers are handled by the configured firm-price rule. Only the exact observed quick-response prompt, immediately following a numeric offer from the same sender, can be ignored for the newest-message check; other intervening messages suppress replies.
- Rule-once, cooldown, durable dedup and at-most-once intents retained. No retries after uncertain sends. No message content or secrets logged by the reply handler.
- Runtime state: `~/.local/state/marketplace-replies/state.json`.
- Tests: `python -m unittest messaging/tests/test_marketplace_replies.py` in an environment with matrix-nio installed.
