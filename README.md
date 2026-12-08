# Chatterbox

Chatterbox moved from Facebook Messenger reverse engineering to a Matrix integration. It runs on Nox as `chatterbox.service`, with its own Matrix device and key store.

Uses the existing mautrix-meta Facebook bridge. Never point a second process at the Chatterbox key store: sharing a device between processes loses key delivery.

## Deployment

- Keep the private seller configuration in `~/.config/marketplace-replies/config.json` (0600).
- Uses the existing Glass SSH alias `nox` (glass-admin, passwordless sudo). Handler files and tests run as brandon; no new sudoers policy is needed.
- Run `./deploy-marketplace-replies.sh` on Glass. It checks authorization, stages and tests the handler in the Chatterbox virtualenv, validates the private configuration and Glide socket, installs atomically, restarts `chatterbox.service`, checks a new invocation and handler readiness, and restores the previous handler on activation failure. The private configuration and durable state are not overwritten.
- On Nox, Matrix session settings and the server backup key are the encrypted systemd credentials `marketplace-matrix.env` and `marketplace-recovery-key` in `/etc/credstore.encrypted/`; the key store is in `~/.local/state/marketplace-replies/store`. Outside systemd the service falls back to `~/.config/marketplace-replies/{matrix.env,recovery-key}` (0600). The device must be cross-signed.
- Inspect `journalctl -u chatterbox.service` for readiness, decryption, skipped events and confirmed sends.

## Listing synchronization

The existing authenticated mautrix Facebook bridge refreshes seller-owned listings every 10 minutes on Nox and writes `/var/lib/chatterbox-listings/listings.json` atomically. No browser, separate login, or Glass runtime dependency. See [bridge extension](mautrix-listings/README.md). Missing, ambiguous or over-45-minute-old snapshots disable replies. Sold, pending and out-of-stock listings are ignored. Matching uses the verified bridge listing title. Check `journalctl -u mautrix-meta.service -g Chatterbox` for refresh results.

## Safety

- Admit live events up to two minutes old. Every minute and on startup, reconcile only the latest unanswered buyer message in verified active listings, up to 24 hours old; never bulk-replay conversations. Completed decisions and durable send attempts remain deduplicated. Admitted events can finish within the configured inference timeout (default 30 minutes), plus a bounded grace period; latest-message, listing and manual-participation checks still apply immediately before send.
- Verified Marketplace Space child, reciprocal parent, Facebook bridge metadata and encrypted room required.
- Retry fresh encrypted events using the live client and verified server key backup, without blocking live sync. New rooms get a short membership-propagation retry; timeline gaps do not discard the latest fresh inbound event.
- Audit historical envelopes for manual participation (excluding confirmed bot echoes); suppress on audit failure, and check newest inbound event immediately before sending.
- Local Glide chooses a safe reply or silence using the recent conversation, seller policy and fresh exact-title listing prices and availability from the seller dashboard. No regex intent matching or remote inference. Unknown prices never use buyer offers as asking prices. Exact bridge delivery/quick-response notices may be ignored only in a short same-sender burst; other intervening messages suppress replies. Rating notices are not reply candidates.
- The existing Glide worker and validated Unix-socket client must be installed on Nox. Inference failure, low confidence or expiry suppresses replies. The client timeout includes time queued behind other local inference jobs. No automatic commitments, invented item details or unsupported prices. General condition questions (any problems, does it work) get a fixed reply saying the item is in good condition and works, so only list items for which that is true; specific details are left to the seller. Handover alerts stay limited to purchase and pickup.
- Reply-intent-once, durable dedup and at-most-once intents retained. Glide can answer distinct follow-up questions immediately; no blanket cooldown. No retries after uncertain sends. No message content or secrets logged by the reply handler.
- Runtime state: `~/.local/state/marketplace-replies/state.json`.
- Tests: `python -m unittest tests/test_marketplace_replies.py` in an environment with `requirements.txt` installed. Tests mock Matrix sends; no buyer is contacted.

## Manual recovery

On Nox, run `chatterbox --manual-reply '!room:server' --event-id '$event'` (omit the event flag to target the latest message). This sends an explicit request to the running service without starting a second client or restarting it. Manual recovery bypasses the automatic age and previously-handled-room gates only; verified Marketplace membership, buyer identity, decryption, latest-message, Glide policy and durable send deduplication still apply. A reported uncertain outcome must not be retried blindly. No bulk historical replay.

If local inference is unavailable, an operator who has reviewed the message may explicitly choose an existing approved reply template (e.g. `--choice decline_offer`). No arbitrary text is accepted. Listing validation, latest-message and send deduplication remain in force.

Use `--dry-run` with manual recovery to preview the selected reply without sending or recording a send attempt.

## Buyer handover alerts

When a buyer is ready, Chatterbox unmutes that conversation and the service notification account (`brandon-runtime.env`, Matrix notification settings) joins it and replies to the buyer's message, mentioning the seller. The ping is an `m.notice` from an account with no bridge login, so it is never sent to the buyer; keep bridge relay mode off and `bridge_notices` false. A push rule (`chatterbox.buyer_ready`) lets that marked notice make a sound. The notice is unencrypted.

`handover_room_id` enables handovers and is the fallback if the in-chat ping fails: an invite-only private Matrix room shared only by the seller and the notification account. Marketplace rooms stay muted until handover. GLiDE classifies readiness separately from safe reply selection in the same request, using the verified asking price. Only actionable purchase/pickup intent above `handover_min_confidence` (default 0.75) triggers a handover. No buyer reply is sent at handover. One durable alert per conversation, retryable with a stable Matrix transaction ID; automation yields to the seller. The fallback room is unencrypted.

To explicitly notify for a reviewed outstanding request: `chatterbox --manual-reply ROOM --choice handover`. This uses the live handler's membership, listing and latest-message checks and does not contact the buyer.
