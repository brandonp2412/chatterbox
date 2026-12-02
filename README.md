# Chatterbox

Chatterbox moved from Facebook Messenger reverse engineering to a Matrix integration. It handles encrypted Marketplace replies through the shared Matrix MCP client on Nox.

Uses the existing mautrix-meta Facebook bridge and the **single** Matrix MCP encryption client on Nox. The standalone service is retired; a user unit cannot conflict with a system unit and sharing a device/store between processes loses key delivery.

## Deployment

- Keep the private seller configuration in `~/.config/marketplace-replies/config.json` (0600).
- Uses the existing Glass SSH alias `nox` (glass-admin, passwordless sudo). Handler files and tests run as brandon; no new sudoers policy is needed.
- Run `./deploy-marketplace-replies.sh` on Glass. It checks authorization, stages and tests the handler in the Matrix virtualenv, validates the private configuration and Glide socket, installs atomically, restarts the shared service, checks a new invocation and handler readiness, and restores the previous handler on activation failure. The private configuration and durable state are not overwritten.
- Set `MARKETPLACE_REPLIES_SCRIPT=/home/brandon/chatterbox/marketplace-replies.py` in `~/matrix-nio-mcp/.env` on Nox. The deploy script restarts the service; never launch a separate Matrix client.
- Inspect `journalctl -u matrix-nio-mcp.service` for Marketplace handler readiness, decryption, skipped events and confirmed sends. Never run a second sync client against this device/store, including the old standalone check.

## Listing synchronization

The existing authenticated mautrix Facebook bridge refreshes seller-owned listings every 10 minutes on Nox and writes `/var/lib/chatterbox-listings/listings.json` atomically. No browser, separate login, or Glass runtime dependency. See [bridge extension](mautrix-listings/README.md). Missing, ambiguous or over-45-minute-old snapshots disable replies. Sold, pending and out-of-stock listings are ignored. Matching uses the verified bridge listing title. Check `journalctl -u mautrix-meta.service -g Chatterbox` for refresh results.

## Safety

- Only post-start live events up to two minutes old; no history/backfill replies.
- Verified Marketplace Space child, reciprocal parent, Facebook bridge metadata and encrypted room required.
- Retry fresh encrypted events using the existing client and verified server key backup, without blocking live sync. New rooms get a short membership-propagation retry; timeline gaps do not discard the latest fresh inbound event.
- Audit historical envelopes for manual participation (excluding confirmed bot echoes); suppress on audit failure, and check newest inbound event immediately before sending.
- Local Glide chooses a safe reply or silence using the recent conversation, seller policy and fresh exact-title listing prices and availability from the seller dashboard. No regex intent matching or remote inference. Unknown prices never use buyer offers as asking prices. Exact bridge delivery/quick-response notices may be ignored only in a short same-sender burst; other intervening messages suppress replies. Rating notices are not reply candidates.
- The existing Glide worker and validated Unix-socket client must be installed on Nox. Inference failure, low confidence or expiry suppresses replies. No automatic commitments, invented item details or unsupported prices.
- Reply-intent-once, durable dedup and at-most-once intents retained. Glide can answer distinct follow-up questions immediately; no blanket cooldown. No retries after uncertain sends. No message content or secrets logged by the reply handler.
- Runtime state: `~/.local/state/marketplace-replies/state.json`.
- Tests: `python -m unittest tests/test_marketplace_replies.py` in an environment with matrix-nio installed. Tests mock Matrix sends; no buyer is contacted.

## Manual recovery

On Nox, run `chatterbox --manual-reply '!room:server' --event-id '$event'` (omit the event flag to target the latest message). This sends an explicit request to the running Matrix handler without starting a second client or restarting the service. Manual recovery bypasses the automatic age and previously-handled-room gates only; verified Marketplace membership, buyer identity, decryption, latest-message, Glide policy and durable send deduplication still apply. A reported uncertain outcome must not be retried blindly. No bulk historical replay.

If local inference is unavailable, an operator who has reviewed the message may explicitly choose an existing approved reply template (e.g. `--choice decline_offer`). No arbitrary text is accepted. Listing validation, latest-message and send deduplication remain in force.

Use `--dry-run` with manual recovery to preview the selected reply without sending or recording a send attempt.
