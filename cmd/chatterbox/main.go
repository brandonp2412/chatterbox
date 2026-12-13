// Command chatterbox answers Facebook Marketplace buyers over Matrix.
//
// --serve runs the reply service on the bot's own encrypted Matrix device.
// --manual-reply asks the running service to reply.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
)

func main() {
	serve := flag.Bool("serve", false, "Run the reply service")
	manual := flag.String("manual-reply", "", "Ask the running service to reply in this room `ROOM_ID`")
	eventID := flag.String("event-id", "", "With --manual-reply: the exact inbound event; otherwise the latest message")
	choice := flag.String("choice", "", "With --manual-reply: an operator-selected reply template; skips inference")
	dryRun := flag.Bool("dry-run", false, "With --manual-reply: preview without sending or recording a send attempt")
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	switch {
	case *manual != "" && !*serve:
		os.Exit(manualReply(*manual, *eventID, *choice, *dryRun))
	case *serve && *manual == "":
		if err := runLive(log); err != nil {
			log.Error("Chatterbox stopped", "error", err.Error())
			os.Exit(1)
		}
	default:
		fmt.Fprintln(os.Stderr, "usage: chatterbox --serve | --manual-reply ROOM_ID [--event-id ID] [--choice KEY] [--dry-run]")
		os.Exit(2)
	}
}

// controlRoomID reads the floor price control room from the Go port's own
// config; a missing file means no control room.
func controlRoomID(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var cfg struct {
		ControlRoomID string `json:"control_room_id"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	return cfg.ControlRoomID, nil
}
