# Chatterbox

Chatterbox answers Facebook Marketplace buyers over Matrix (through the
mautrix-meta bridge), then hands a ready buyer over to the seller with the
pickup address.

    chatterbox --serve
    chatterbox --manual-reply ROOM [--event-id E] [--choice KEY|handover] [--dry-run]

`--serve` syncs as the bot's own encrypted Matrix device, asks Glide what each
new buyer message wants, and answers with the replies in the config. It
recovers chats it missed while down and chats that open while it runs,
re-sends pending handover notices, alerts the seller every minute about chats
nobody answered, and serves the manual-reply and one-shot request files.
`--manual-reply` asks the running service to answer one chat (or preview the
answer with `--dry-run`).

## Files

- Config: `~/.config/marketplace-replies/config.json` (see
  `marketplace-replies.example.json`).
- State: `~/.local/state/marketplace-replies/state.json`.
- Encryption store and floor prices: `~/.local/state/chatterbox-go`.
- Credentials come from systemd (`LoadCredentialEncrypted`, see
  `systemd/chatterbox-go.service`): `marketplace-matrix.env`,
  `marketplace-recovery-key` and `marketplace-runtime.env`.

On its first start the service imports the bot device's identity, room keys
and trusted and ignored device lists from the older nio store named by
`MATRIX_STORE_PATH`. After that it keeps its own store. It refuses to start
while the old `chatterbox.service` is active and locks its state directory,
so two copies never answer the same buyer.

## Build and test

Pure Go, no cgo:

    CGO_ENABLED=0 go build -tags goolm -o chatterbox ./cmd/chatterbox
    CGO_ENABLED=0 go test -tags goolm ./...

`internal/chatterbox/testdata/golden.json` holds outputs of the original
Python service's functions, so the Go code keeps matching them.

## Secret floor prices

Each listing can have a secret lowest price. When Glide picks
`decline_offer` for a listing with a floor below its asking price:

- below the floor (or "best price?"), it counters once at the floor
  ("The lowest I can do is $60."), then answers every later low offer with
  "Sorry, $60 is as low as I can go." The seller is never pinged for these;
- at or above the floor it takes the highest amount the buyer named
  ("Yes, $65 works for me!"), even above the asking price, then hands the
  chat over with the pickup address and a ping saying the agreed amount.
  That ping, on a closed deal, is the only one floors cause;
- an offer at or above the floor tied to delivery, a swap or extra items gets
  the amount without the condition ("$65 works for me, but it's pickup only");
- a number that is not a clear amount gets "Sorry, what price were you thinking?".

Without a floor the "sticking with $X" reply is unchanged, and the Glide
request is the same either way.

Floors live in `~/.local/state/chatterbox-go/floors.json` and are set from a
Matrix room named in `~/.config/chatterbox-go/config.json`:

    {"control_room_id": "!room:server"}

The room must be unencrypted. Only the bot's own user may send commands:
`floors`, `floor <listing words> <amount>`, `floor <listing words> off`,
`help`. The bot answers with `m.notice`, and that client may post only there.

`mautrix-listings/` holds the bridge extension that writes the seller's
listings snapshot Chatterbox reads.
