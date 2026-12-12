# Chatterbox in Go

A port of `marketplace-replies.py`. For now it runs only in **shadow mode**:

    chatterbox --serve --shadow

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

Not yet ported: live sending (needs its own Matrix device and Olm session
store), the manual-reply and one-shot request files, and pending-handover
redelivery. Those come with the cutover.
