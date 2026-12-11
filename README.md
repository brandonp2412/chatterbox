# Chatterbox

Automatically reply to facebook marketplace listings.
Chatterbox handles the rigamarole of "is this available?" followed
by many questions that are already answered by your listing
description. Configured by default to stay on-point and hold
the line with your specified pricing.

## Prerequisites

Chatterbox doesn't talk to Facebook directly. You need these first:

1. Matrix homeserver. Install [Synapse](https://element-hq.github.io/synapse/latest/setup/installation.html) or [Conduit](https://conduit.rs/) behind a domain with TLS (more in the [server list](https://matrix.org/ecosystem/servers/)). Make a user for yourself and sign in with a client like [Element](https://element.io/download) so you can see the rooms.
2. mautrix-meta, which bridges Messenger and Marketplace chats into Matrix. Follow the [setup docs](https://docs.mau.fi/bridges/go/meta/index.html) ([source](https://github.com/mautrix/meta)). Generate the config, [register the appservice](https://element-hq.github.io/synapse/latest/application_services.html) with your homeserver, run it as a service, and turn on encryption for the bridge.
3. Facebook login. DM the bridge bot (`@metabot:your.server`), send `login` and follow the [authentication docs](https://docs.mau.fi/bridges/go/meta/authentication.html). Once it works, Marketplace chats show up in a Matrix space. You'll need that space's room ID and the bridged Facebook user ID (`@facebook_<id>:your.server`) for `config.json`.
4. Listing snapshots. Build the patched bridge from [mautrix-listings](mautrix-listings/README.md).
5. Local Glide inference. Chatterbox loads the client from `~/.local/share/glide-decision/local_decision.py`, and the deploy script checks for `/run/user/<uid>/glide-decision/worker.sock` for the service user. Run Glide as that user (for example as a systemd user service, with [`loginctl enable-linger`](https://www.freedesktop.org/software/systemd/man/latest/loginctl.html) so it survives logout) and make sure the socket exists before deploying.
6. A separate Matrix account for Chatterbox, with an access token and recovery key stored as the service credentials (`matrix.env` and `recovery-key`, see `systemd/chatterbox.service`). Join it to the Marketplace space. The handover room is optional and must be invite-only.
7. Python 3.12+ and [uv](https://docs.astral.sh/uv/). Dependencies live in `pyproject.toml` (locked in `uv.lock`) and include [matrix-nio](https://github.com/matrix-nio/matrix-nio) with E2E support. On the host, create the service virtualenv with `uv sync --no-dev` in the checkout; the deploy script expects `.venv/bin/python` there.

## Configuration

Settings live in `~/.config/marketplace-replies/config.json` (see `marketplace-replies.example.json`). Secrets go in `matrix.env`, `recovery-key` and `runtime.env` in the same folder, or as systemd credentials when run as a service.

Glide only chooses between fixed replies; it never writes text. The replies are built in code and you adjust them in the config:

- `pickup_location`: the place named in pickup replies, for example `"Suburb, near City"`. If it's empty, the pickup, delivery and availability-plus-pickup replies are not offered.
- `pickup_address`: the exact address. When Glide decides a buyer is ready (they accept the price, arrange a time or ask for the address after committing), Chatterbox sends this address as its closing message and only then pings you. It is never sent in chats you've replied to yourself, and a failed or uncertain send is never retried; the ping says whether it went. Leave it empty to hand over without it.
- `pickup_address_message`: the text of that closing message. It must contain `{address}` and can use `{price}`, `{listed}` and `{pickup}`. Default `"Great! The pickup address is {address}."`.
- `replies`: reply text, keyed by name. Defaults exist for `greeting`, `decline_offer`, `price_question`, `acknowledge`, `availability` and the pickup ones. `payment`, `hold`, `condition` and `pickup_payment` are only offered if you write them here. Templates can use `{price}`, `{listed}` and `{pickup}`.
- `policy`: optional list of sentences describing your terms (firm price, payment, shipping, item condition). All of them are added to the Glide prompt as background, in order, together with the pickup location. Glide uses them to decide which reply fits; none is "picked". Keep them consistent with your `replies`. The default is just "The seller's price is firm."
- `currency_symbol`: shown in handover alerts. Default `$`.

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
uv sync
uv run ruff format --check .
uv run ruff check .
uv run ty check
uv run python -m unittest discover -s tests
```
