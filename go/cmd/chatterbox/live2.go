package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/brandonp2412/chatterbox/go/internal/chatterbox"
)

func startLive(log *slog.Logger, home, creds, dir string, cfg *chatterbox.Config, env map[string]string) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	user, device := env["MATRIX_USER_ID"], env["MATRIX_DEVICE_ID"]
	homeserver, token := env["MATRIX_HOMESERVER_URL"], env["MATRIX_ACCESS_TOKEN"]
	if user == "" || device == "" || homeserver == "" || token == "" {
		return fmt.Errorf("the Matrix session file is incomplete")
	}
	floorsPath := filepath.Join(dir, "floors.json")
	if err := seedFloors(floorsPath, filepath.Join(home, ".local/state/chatterbox-shadow/floors.json")); err != nil {
		return err
	}
	floors, err := chatterbox.LoadFloors(floorsPath)
	if err != nil {
		return err
	}
	if room, err := controlRoomID(filepath.Join(home, ".config/chatterbox-go/config.json")); err != nil {
		return err
	} else if room != "" {
		control := &chatterbox.ControlRoom{
			RoomID: room, Floors: floors, ListingsPath: chatterbox.DefaultListingsPath(),
			Owners: map[string]bool{user: true}, Log: log,
			API: chatterbox.NewControlAPI(homeserver, token, room),
		}
		if err := control.Check(); err != nil {
			log.Error("Floor price control room disabled", "error", err.Error())
		} else {
			go control.Run()
		}
	}
	reads := chatterbox.NewMatrixAPI(homeserver, token, true)
	var backup *chatterbox.BackupDecryptor
	if key, err := os.ReadFile(filepath.Join(creds, "marketplace-recovery-key")); err != nil {
		log.Error("Key backup unavailable", "error_type", fmt.Sprintf("%T", err))
	} else if backup, err = chatterbox.NewBackupDecryptor(reads, string(key)); err != nil {
		log.Error("Key backup unavailable", "error", err.Error())
		backup = nil
	}
	var notify *chatterbox.MatrixAPI
	if rt, err := chatterbox.ReadEnv(filepath.Join(creds, "marketplace-runtime.env")); err != nil {
		log.Error("Notification account unavailable: seller pings will fail")
	} else {
		notify = chatterbox.NewMatrixAPI(rt["MATRIX_NOTIFY_HOMESERVER"], rt["MATRIX_NOTIFY_ACCESS_TOKEN"], false)
	}
	nioStem := filepath.Join(env["MATRIX_STORE_PATH"], user+"_"+device)
	lc, err := chatterbox.OpenLiveCrypto(ctx, chatterbox.LiveCryptoOptions{
		Homeserver: homeserver, UserID: user, DeviceID: device, AccessToken: token,
		Dir: filepath.Join(dir, "crypto"), NioStore: nioStem + ".db", NioDeviceLists: nioStem,
		PinnedMaster: env["MATRIX_TRUSTED_MASTER_KEY"], Log: log,
	})
	if err != nil {
		return fmt.Errorf("Matrix device: %w", err)
	}
	live := &chatterbox.Live{
		Cfg: cfg, UserID: user, API: reads, Seller: chatterbox.NewMatrixAPI(homeserver, token, false),
		Notify: notify, Crypto: lc, Backup: backup, Decider: chatterbox.GlideClient{},
		ListingsPath: chatterbox.DefaultListingsPath(),
		StatePath:    filepath.Join(home, ".local/state/marketplace-replies/state.json"),
		Floors:       floors, Log: log,
	}
	err = live.Run(ctx)
	if ctx.Err() != nil {
		return nil // stopped by systemd
	}
	return err
}
