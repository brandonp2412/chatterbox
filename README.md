# Chatterbox

Chatterbox replies to Marketplace messages through the existing mautrix-meta Matrix bridge. It runs as `chatterbox.service` and uses its own Matrix device and key store. Do not run another process against that store.

## Setup and deployment

- Keep seller settings in `~/.config/marketplace-replies/config.json` with mode `0600`.
- Set `CHATTERBOX_DEPLOY_HOST` to the SSH host alias, then run `./deploy-marketplace-replies.sh`. The script tests and installs the handler, restarts the service, and checks readiness.
- Set `CHATTERBOX_SERVICE_USER` to the service account if it differs from `chatterbox`; configure the unit to run as that account.
- The existing bridge extension refreshes listings. See [mautrix-listings](mautrix-listings/README.md). Replies are disabled if the listing snapshot is missing, ambiguous, or stale.
- Check service logs with `journalctl -u chatterbox.service` on the host.

## Replies

Chatterbox replies only in verified, encrypted Marketplace rooms with a fresh listing match. It uses local Glide inference and suppresses replies when checks fail. It avoids unsupported prices and commitments; only list items that are in good condition and work.

To preview a manual reply without sending:

```sh
chatterbox --manual-reply '!room:server' --dry-run
```

To send a reviewed manual reply, omit `--dry-run`. To target a specific event, add `--event-id '$event'`. Manual replies still enforce membership, listing, latest-message, policy, and deduplication checks. Never retry an uncertain send or bulk replay history.

## Tests

```sh
python -m unittest tests/test_marketplace_replies.py
```
