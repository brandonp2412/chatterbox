// Command chatterbox answers Facebook Marketplace buyers over Matrix.
//
// This Go port currently runs only in shadow mode: it reads the same rooms
// as the live Python service, decides what it would do, logs that, and
// compares it with what Python actually did. It never sends anything.
package main

import (
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/brandonp2412/chatterbox/go/internal/chatterbox"
)

func main() {
	serve := flag.Bool("serve", false, "Run the reply service")
	shadow := flag.Bool("shadow", false, "Only log what would be sent, and compare with the live Python service")
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if !*serve {
		fmt.Fprintln(os.Stderr, "usage: chatterbox --serve --shadow")
		os.Exit(2)
	}
	if !*shadow {
		fmt.Fprintln(os.Stderr, "live mode is not ported yet: run with --shadow")
		os.Exit(2)
	}
	if err := runShadow(log); err != nil {
		log.Error("Shadow stopped", "error", err.Error())
		os.Exit(1)
	}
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
	s := &chatterbox.Shadow{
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
