// Command chatterbox answers Facebook Marketplace buyers over Matrix.
//
// --serve runs the reply service on the bot's own encrypted Matrix device.
// --serve --shadow only reads, logs what it would do and compares that with
// the old Python service. --manual-reply asks the running service to reply.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/brandonp2412/chatterbox/go/internal/chatterbox"
)

func main() {
	serve := flag.Bool("serve", false, "Run the reply service")
	shadow := flag.Bool("shadow", false, "With --serve: only log what would be sent, and compare with the Python service")
	manual := flag.String("manual-reply", "", "Ask the running service to reply in this room `ROOM_ID`")
	eventID := flag.String("event-id", "", "With --manual-reply: the exact inbound event; otherwise the latest message")
	choice := flag.String("choice", "", "With --manual-reply: an operator-selected reply template; skips inference")
	dryRun := flag.Bool("dry-run", false, "With --manual-reply: preview without sending or recording a send attempt")
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	switch {
	case *manual != "" && !*serve:
		os.Exit(manualReply(*manual, *eventID, *choice, *dryRun))
	case *serve && *manual == "" && *shadow:
		if err := runShadow(log); err != nil {
			log.Error("Shadow stopped", "error", err.Error())
			os.Exit(1)
		}
	case *serve && *manual == "":
		if err := runLive(log); err != nil {
			log.Error("Chatterbox stopped", "error", err.Error())
			os.Exit(1)
		}
	default:
		fmt.Fprintln(os.Stderr, "usage: chatterbox --serve [--shadow] | --manual-reply ROOM_ID [--event-id ID] [--choice KEY] [--dry-run]")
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

func runShadow(log *slog.Logger) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	creds := os.Getenv("CREDENTIALS_DIRECTORY")
	if creds == "" {
		return fmt.Errorf("no CREDENTIALS_DIRECTORY: run under systemd with the Matrix credentials loaded")
	}
	cfg, err := chatterbox.LoadConfig(filepath.Join(home, ".config/marketplace-replies/config.json"))
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	env, err := chatterbox.ReadEnv(filepath.Join(creds, "marketplace-matrix.env"))
	if err != nil {
		return err
	}
	recoveryKey, err := os.ReadFile(filepath.Join(creds, "marketplace-recovery-key"))
	if err != nil {
		return err
	}
	api := chatterbox.NewMatrixAPI(env["MATRIX_HOMESERVER_URL"], env["MATRIX_ACCESS_TOKEN"], true)
	decrypt, err := chatterbox.NewBackupDecryptor(api, string(recoveryKey))
	if err != nil {
		return fmt.Errorf("key backup: %w", err)
	}
	dir := os.Getenv("CHATTERBOX_SHADOW_DIR")
	if dir == "" {
		dir = filepath.Join(home, ".local/state/chatterbox-shadow")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	floors, err := chatterbox.LoadFloors(filepath.Join(dir, "floors.json"))
	if err != nil {
		return err
	}
	if room, err := controlRoomID(filepath.Join(home, ".config/chatterbox-go/config.json")); err != nil {
		return err
	} else if room != "" {
		owners := map[string]bool{env["MATRIX_USER_ID"]: true}
		control := &chatterbox.ControlRoom{
			RoomID: room, Floors: floors, ListingsPath: chatterbox.DefaultListingsPath(), Owners: owners, Log: log,
			API: chatterbox.NewControlAPI(env["MATRIX_HOMESERVER_URL"], env["MATRIX_ACCESS_TOKEN"], room),
		}
		if err := control.Check(); err != nil {
			log.Error("Floor price control room disabled", "error", err.Error())
		} else {
			go control.Run()
		}
	}
	s := &chatterbox.Shadow{
		Floors:       floors,
		Cfg:          cfg,
		UserID:       env["MATRIX_USER_ID"],
		API:          api,
		Decrypt:      decrypt,
		Decider:      chatterbox.GlideClient{},
		Watcher:      &chatterbox.PythonWatcher{Path: filepath.Join(home, ".local/state/marketplace-replies/state.json"), Log: log},
		ListingsPath: chatterbox.DefaultListingsPath(),
		Dir:          dir,
		PythonUnit:   "chatterbox.service",
		Log:          log,
	}
	return s.Run()
}
