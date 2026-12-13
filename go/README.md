# Chatterbox in Go

A port of `marketplace-replies.py` that now replaces it:

    chatterbox --serve            # live: answers buyers (chatterbox-go.service)
    chatterbox --serve --shadow   # read-only comparison with the Python service
    chatterbox --manual-reply ROOM [--event-id E] [--choice KEY|handover] [--dry-run]

## Live mode

Live mode does everything the Python service did: it syncs as the bot
device CHATTERBOXNOX2, answers buyers with the same Glide decisions, recovers
missed and new-join messages, re-sends pending handover notices, alerts on
unanswered chats every minute, pings the seller on closed deals, and serves
the manual-reply and one-shot request files. It reads and writes the Python
service's `state.json`, so the two stay interchangeable.

On its first start it imports the bot's identity, its 219 room keys and its
trusted and ignored device lists from the Python (nio) store into its own
store in `~/.local/state/chatterbox-go/crypto`. Olm sessions are not carried
over: new ones are made as needed, and the server key backup covers older
messages. It refuses to start while `chatterbox.service` is active and holds a
lock on its state directory, so two copies never answer the same buyer.

Switch over with `sudo go/cutover.sh` (backs up the Python state, installs
`systemd/chatterbox-go.service`, disables the Python and shadow units). Go back
with `sudo go/rollback.sh`; the Python bot then has older sessions than its
buyers expect, so a few messages may wait on a key request.

## Shadow mode

Shadow mode reads the same Marketplace rooms as the live Python service,
decrypts them from the server key backup, makes the same decisions (same
Glide request, byte for byte), and logs what it would have sent. It never
sends, reacts, marks anything read, syncs, or writes the Python service's
files: its Matrix client refuses every method but GET, and the systemd unit
mounts the live config and state read-only.

For every new message it writes one line to
`~/.local/state/chatterbox-shadow/comparisons.jsonl` and the journal
(`SHADOW MATCH` / `SHADOW MISMATCH`) comparing its decision with what Python
actually did, read from Python's `state.json`. It waits for Python to decide
before asking Glide itself, so the live service is never slowed down, and it
judges every event by the clock and timeline Python saw when it decided.

Build (pure Go, no cgo):

    cd go && CGO_ENABLED=0 go build -tags goolm -o chatterbox ./cmd/chatterbox

Tests: `go test ./...`. `internal/chatterbox/testdata/golden.json` holds
outputs of the Python functions (`testdata/gen_golden.py ../marketplace-replies.py`),
so the Go port must match them exactly.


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

Without a floor the old "sticking with $X" reply is unchanged, and the Glide
request is the same either way. In shadow mode a floor-price decision counts
as a match when Python made Glide's original pick (or stayed quiet), and the
comparison carries a note.

Floors live in `~/.local/state/chatterbox-shadow/floors.json` and are set
from a Matrix room named in `~/.config/chatterbox-go/config.json`:

    {"control_room_id": "!room:server"}

The room must be unencrypted (replies there need no Olm device). Only the
bot's own user may send commands: `floors`, `floor <listing words> <amount>`,
`floor <listing words> off`, `help`. The bot answers with `m.notice`. Its
client for that room may only post notices there; the shadow's own client
stays strictly read-only.
