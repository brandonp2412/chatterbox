package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/brandonp2412/chatterbox/go/internal/chatterbox"
)

// manualReply mirrors the Python CLI: it asks the running service to reply
// to one chat and prints the outcome.
func manualReply(room, eventID, choice string, dryRun bool) int {
	if !strings.HasPrefix(room, "!") || !strings.Contains(room, ":") {
		fmt.Fprintln(os.Stderr, "Specify an exact Matrix room ID")
		return 2
	}
	if eventID != "" && !strings.HasPrefix(eventID, "$") {
		fmt.Fprintln(os.Stderr, "Specify an exact Matrix event ID")
		return 2
	}
	if choice != "" && choice != "handover" && !chatterbox.ReplyKeys[choice] {
		fmt.Fprintln(os.Stderr, "Unknown --choice")
		return 2
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	dir := filepath.Join(home, ".local/state/marketplace-replies/manual-replies")
	idBytes := make([]byte, 16)
	rand.Read(idBytes)
	id := hex.EncodeToString(idBytes)
	request := filepath.Join(dir, id+".request.json")
	result := filepath.Join(dir, id+".result.json")
	optional := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	body := map[string]any{
		"room_id": room, "event_id": optional(eventID), "choice": optional(choice),
		"dry_run": dryRun, "created_at": float64(time.Now().UnixNano()) / 1e9,
	}
	if err := chatterbox.WriteAtomic(request, body); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	wait := time.Duration(chatterbox.ManualRequestMaxAgeSeconds+chatterbox.MaxGlideTimeoutSeconds+chatterbox.ReplyGraceSeconds) * time.Second
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(result); err == nil {
			var outcome map[string]any
			if err := json.Unmarshal(raw, &outcome); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			fmt.Println(strings.TrimSpace(string(raw)))
			switch outcome["status"] {
			case "sent", "already_sent", "would_reply", "would_not_reply", "would_notify", "notified",
				"listing_inactive", "listing_unverified":
				return 0
			}
			return 1
		}
		time.Sleep(500 * time.Millisecond)
	}
	fmt.Fprintf(os.Stderr, "Request outcome unknown; inspect %s before retrying\n", result)
	return 1
}
