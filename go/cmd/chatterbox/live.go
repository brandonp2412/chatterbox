package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/brandonp2412/chatterbox/go/internal/chatterbox"
)

// pythonUnit is the old service. It must never run beside the Go service:
// both would be the same Matrix device.
const pythonUnit = "chatterbox.service"

func unitActive(unit string) bool {
	return exec.Command("systemctl", "is-active", "--quiet", unit).Run() == nil
}

// lockDir holds an exclusive lock for the life of the process.
func lockDir(dir string) error {
	f, err := os.OpenFile(filepath.Join(dir, "live.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return errors.New("another Go Chatterbox is already running")
	}
	return nil // f stays open, so the lock stays held
}

// seedFloors copies the shadow's floor prices the first time the live
// service starts, so prices set during the shadow run carry over.
func seedFloors(path, shadowPath string) error {
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	raw, err := os.ReadFile(shadowPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o600)
}

func runLive(log *slog.Logger) error {
	if unitActive(pythonUnit) {
		return fmt.Errorf("%s is running: stop it first, the two must never run together", pythonUnit)
	}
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
	dir := os.Getenv("CHATTERBOX_LIVE_DIR")
	if dir == "" {
		dir = filepath.Join(home, ".local/state/chatterbox-go")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := lockDir(dir); err != nil {
		return err
	}
	return startLive(log, home, creds, dir, cfg, env)
}
