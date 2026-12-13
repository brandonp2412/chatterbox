package chatterbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// LiveCrypto is the bot's own end-to-end encrypted Matrix device: the same
// device the Python service used, carried over from its nio key store.
type LiveCrypto struct {
	Client *mautrix.Client
	Mach   *crypto.OlmMachine
	Store  *crypto.SQLCryptoStore
	State  mautrix.StateStore
	// PinnedMaster is the account's cross-signing master key. Own devices
	// signed under it are trusted, as in Python's trust_own_device.
	PinnedMaster string
	// Trusted and Ignored are nio's device lists, matched by Ed25519 key.
	Trusted DeviceList
	Ignored DeviceList
	Log     *slog.Logger

	sendMu sync.Mutex
}

// LiveCryptoOptions say where the device's keys live.
type LiveCryptoOptions struct {
	Homeserver, UserID, DeviceID, AccessToken string
	// Dir holds the Go key store (crypto.db) and its pickle key.
	Dir string
	// NioStore is the Python service's key store, imported once when the Go
	// store is new. NioDeviceLists is the stem of its device list files.
	NioStore, NioDeviceLists string
	PinnedMaster             string
	Log                      *slog.Logger
}

// ErrUnverifiedDevice stops a send, as nio's OlmUnverifiedDeviceError did.
var ErrUnverifiedDevice = errors.New("room has an unverified device")

func zeroLog() zerolog.Logger {
	return zerolog.New(zerolog.ConsoleWriter{Out: os.Stderr, NoColor: true, PartsExclude: []string{zerolog.TimestampFieldName}}).
		Level(zerolog.WarnLevel)
}

func loadOrCreateKey(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err == nil {
		if len(raw) != 32 {
			return nil, fmt.Errorf("%s: want 32 bytes", path)
		}
		return raw, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, key, 0o600); err != nil {
		return nil, err
	}
	return key, nil
}

// OpenLiveCrypto opens the Go key store, importing the nio store the first
// time, and checks the device's identity keys against the homeserver.
func OpenLiveCrypto(ctx context.Context, o LiveCryptoOptions) (*LiveCrypto, error) {
	if err := os.MkdirAll(o.Dir, 0o700); err != nil {
		return nil, err
	}
	pickleKey, err := loadOrCreateKey(filepath.Join(o.Dir, "pickle.key"))
	if err != nil {
		return nil, err
	}
	db, err := dbutil.NewWithDialect(sqliteURI(filepath.Join(o.Dir, "crypto.db"),
		"_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_txlock=immediate"), "sqlite")
	if err != nil {
		return nil, err
	}
	zl := zeroLog()
	store := crypto.NewSQLCryptoStore(db, dbutil.ZeroLogger(zl), o.UserID, id.DeviceID(o.DeviceID), pickleKey)
	if err := store.DB.Upgrade(ctx); err != nil {
		return nil, fmt.Errorf("key store: %w", err)
	}
	if acct, err := store.GetAccount(ctx); err != nil {
		return nil, err
	} else if acct == nil {
		if o.NioStore == "" {
			return nil, errors.New("no device keys: the Go key store is empty and no nio store was given")
		}
		if err := importNio(ctx, store, o); err != nil {
			return nil, fmt.Errorf("importing the nio key store: %w", err)
		}
	}
	cli, err := mautrix.NewClient(o.Homeserver, id.UserID(o.UserID), o.AccessToken)
	if err != nil {
		return nil, err
	}
	cli.DeviceID = id.DeviceID(o.DeviceID)
	cli.Log = zl
	state := mautrix.NewMemoryStateStore()
	cli.StateStore = state
	mach := crypto.NewOlmMachine(cli, &zl, store, state.(crypto.StateStore))
	// Room keys go only to devices this service has verified (nio's
	// ignore_unverified_devices=False); unknown devices stop a send.
	mach.SendKeysMinTrust = id.TrustStateVerified
	mach.ShareKeysMinTrust = id.TrustStateVerified
	if err := mach.Load(ctx); err != nil {
		return nil, err
	}
	lc := &LiveCrypto{Client: cli, Mach: mach, Store: store, State: state, PinnedMaster: o.PinnedMaster, Log: o.Log}
	if lc.Log == nil {
		lc.Log = slog.Default()
	}
	if lc.Trusted, err = readListJSON(filepath.Join(o.Dir, "trusted_devices.json")); err != nil {
		return nil, err
	}
	if lc.Ignored, err = readListJSON(filepath.Join(o.Dir, "ignored_devices.json")); err != nil {
		return nil, err
	}
	if err := lc.checkIdentity(ctx); err != nil {
		return nil, err
	}
	return lc, nil
}

func readListJSON(path string) (DeviceList, error) {
	out := DeviceList{}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	return out, json.Unmarshal(raw, &out)
}

func importNio(ctx context.Context, store *crypto.SQLCryptoStore, o LiveCryptoOptions) error {
	nio, err := ReadNioStore(o.NioStore, "DEFAULT_KEY")
	if err != nil {
		return err
	}
	if nio.UserID != o.UserID || nio.DeviceID != o.DeviceID {
		return errors.New("the nio store belongs to another device")
	}
	trusted, err := ReadDeviceList(o.NioDeviceLists + ".trusted_devices")
	if err != nil {
		return err
	}
	// nio blacklisted and ignored devices both get no keys.
	ignored := DeviceList{}
	for _, kind := range []string{"ignored_devices", "blacklisted_devices"} {
		list, err := ReadDeviceList(o.NioDeviceLists + "." + kind)
		if err != nil {
			return err
		}
		for k, v := range list {
			ignored[k] = v
		}
	}
	if err := WriteAtomic(filepath.Join(o.Dir, "trusted_devices.json"), trusted); err != nil {
		return err
	}
	if err := WriteAtomic(filepath.Join(o.Dir, "ignored_devices.json"), ignored); err != nil {
		return err
	}
	for _, igs := range nio.Sessions {
		if err := store.PutGroupSession(ctx, igs); err != nil {
			return err
		}
	}
	if nio.SyncToken != "" {
		if err := store.PutNextBatch(ctx, nio.SyncToken); err != nil {
			return err
		}
	}
	// The account goes last: until it is stored, the next start imports again.
	if err := store.PutAccount(ctx, nio.Account); err != nil {
		return err
	}
	if o.Log != nil {
		o.Log.Info("Imported the Python service's Matrix device", "room_keys", len(nio.Sessions), "skipped", nio.Skipped)
	}
	return nil
}

// checkIdentity refuses to run unless the homeserver lists this device with
// exactly the identity keys in the store.
func (lc *LiveCrypto) checkIdentity(ctx context.Context) error {
	own := lc.Mach.OwnIdentity()
	resp, err := lc.Client.QueryKeys(ctx, &mautrix.ReqQueryKeys{
		DeviceKeys: mautrix.DeviceKeysRequest{lc.Client.UserID: {lc.Client.DeviceID}},
	})
	if err != nil {
		return fmt.Errorf("checking device keys: %w", err)
	}
	keys, ok := resp.DeviceKeys[lc.Client.UserID][lc.Client.DeviceID]
	if !ok {
		return errors.New("the homeserver does not list this device")
	}
	ed := keys.Keys.GetEd25519(lc.Client.DeviceID)
	curve := keys.Keys.GetCurve25519(lc.Client.DeviceID)
	if ed != own.SigningKey || curve != own.IdentityKey {
		return errors.New("this device's keys on the homeserver differ from the key store")
	}
	return nil
}

// SyncHandler gets each sync response after the key machinery has seen it.
// first is true for the initial full-state sync.
type SyncHandler func(resp *mautrix.RespSync, first bool)

// ErrTokenInvalid ends the service, as Python's sync_failed did.
var ErrTokenInvalid = errors.New("Matrix access token is no longer valid")

// Sync runs the sync loop forever: room state into the state store, to-device
// messages and key counts into the Olm machine, then the handler.
func (lc *LiveCrypto) Sync(ctx context.Context, handle SyncHandler) error {
	since, err := lc.Store.GetNextBatch(ctx)
	if err != nil {
		return err
	}
	first := true
	failures := 0
	for {
		timeout := 30_000
		if first {
			timeout = 0
		}
		resp, err := lc.Client.FullSyncRequest(ctx, mautrix.ReqSync{
			Timeout: timeout, Since: since, FullState: first, SetPresence: event.PresenceOffline,
		})
		if err != nil {
			if errors.Is(err, mautrix.MUnknownToken) {
				return ErrTokenInvalid
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			failures++
			lc.Log.Warn("Matrix sync failed; retrying", "error", err.Error())
			sleepCtx(ctx, min(failures, 6)*5)
			continue
		}
		failures = 0
		lc.applyState(ctx, resp)
		lc.Mach.ProcessSyncResponse(ctx, resp, since)
		handle(resp, first)
		since = resp.NextBatch
		if err := lc.Store.PutNextBatch(ctx, since); err != nil {
			lc.Log.Warn("Could not save the sync position", "error", err.Error())
		}
		first = false
	}
}

func (lc *LiveCrypto) applyState(ctx context.Context, resp *mautrix.RespSync) {
	apply := func(room id.RoomID, events []*event.Event, timeline bool) {
		for _, evt := range events {
			if timeline && evt.StateKey == nil {
				continue
			}
			evt.RoomID = room
			_ = evt.Content.ParseRaw(evt.Type)
			mautrix.UpdateStateStore(ctx, lc.State, evt)
			if evt.Type == event.StateMember {
				lc.Mach.HandleMemberEvent(ctx, evt)
			}
		}
	}
	for room, data := range resp.Rooms.Join {
		apply(room, data.State.Events, false)
		apply(room, data.Timeline.Events, true)
	}
	for room, data := range resp.Rooms.Invite {
		apply(room, data.State.Events, false)
	}
	for room, data := range resp.Rooms.Leave {
		apply(room, data.State.Events, false)
		apply(room, data.Timeline.Events, true)
	}
}

func sleepCtx(ctx context.Context, seconds int) {
	t := time.NewTimer(time.Duration(seconds) * time.Second)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// Encrypted reports whether the state store knows the room as encrypted.
func (lc *LiveCrypto) Encrypted(ctx context.Context, room string) bool {
	ok, _ := lc.State.IsEncrypted(ctx, id.RoomID(room))
	return ok
}

// Decrypt opens a megolm event with the device's own room keys.
func (lc *LiveCrypto) Decrypt(ctx context.Context, room string, raw RawEvent) (*TextEvent, error) {
	if raw.Type == "m.room.message" {
		return textFromContent(raw, raw.Content), nil
	}
	if raw.Type != "m.room.encrypted" {
		return nil, nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	evt := &event.Event{}
	if err := json.Unmarshal(data, evt); err != nil {
		return nil, err
	}
	evt.RoomID = id.RoomID(room)
	if err := evt.Content.ParseRaw(evt.Type); err != nil {
		return nil, err
	}
	dec, err := lc.Mach.DecryptMegolmEvent(ctx, evt)
	if err != nil {
		return nil, err
	}
	if dec.Type != event.EventMessage {
		return nil, nil
	}
	var content map[string]any
	d := json.NewDecoder(bytes.NewReader(dec.Content.VeryRaw))
	d.UseNumber()
	if err := d.Decode(&content); err != nil || content == nil {
		return nil, err
	}
	if _, ok := content["m.relates_to"]; !ok {
		if rel, ok := raw.Content["m.relates_to"]; ok {
			content["m.relates_to"] = rel
		}
	}
	return textFromContent(raw, content), nil
}

// RequestKey asks the account's other devices for a missing room key, as
// matrix-nio's request_room_key did.
func (lc *LiveCrypto) RequestKey(ctx context.Context, room string, raw RawEvent) error {
	sessionID, _ := raw.Content["session_id"].(string)
	senderKey, _ := raw.Content["sender_key"].(string)
	if sessionID == "" {
		return errors.New("not a megolm event")
	}
	return lc.Mach.SendRoomKeyRequest(ctx, id.RoomID(room), id.SenderKey(senderKey), id.SessionID(sessionID), "",
		map[id.UserID][]id.DeviceID{lc.Client.UserID: {"*"}})
}

// deviceTrust settles one device the way the Python service did: nio's
// ignored devices get no keys, its verified devices and own devices signed
// under the pinned master key are verified, anything else stops the send.
func (lc *LiveCrypto) deviceTrust(ctx context.Context, d *id.Device) error {
	if d.Trust == id.TrustStateVerified || d.Trust == id.TrustStateBlacklisted {
		return nil
	}
	key := string(d.UserID) + "|" + string(d.DeviceID)
	set := func(t id.TrustState) error {
		d.Trust = t
		return lc.Store.PutDevice(ctx, d.UserID, d)
	}
	if k, ok := lc.Ignored[key]; ok && k == string(d.SigningKey) {
		return set(id.TrustStateBlacklisted)
	}
	if k, ok := lc.Trusted[key]; ok && k == string(d.SigningKey) {
		return set(id.TrustStateVerified)
	}
	if d.UserID == lc.Client.UserID && lc.PinnedMaster != "" {
		keys, err := lc.Store.GetCrossSigningKeys(ctx, d.UserID)
		if err != nil {
			return err
		}
		if master, ok := keys[id.XSUsageMaster]; ok && string(master.Key) == lc.PinnedMaster {
			if trust, err := lc.Mach.ResolveTrustContext(ctx, d); err == nil && trust >= id.TrustStateCrossSignedTOFU {
				lc.Log.Info("Trusted own cross-signed device", "device", string(d.DeviceID))
				return set(id.TrustStateVerified)
			}
		}
	}
	return fmt.Errorf("%w: %s %s", ErrUnverifiedDevice, d.UserID, d.DeviceID)
}

func (lc *LiveCrypto) checkRoomDevices(ctx context.Context, room id.RoomID, members []id.UserID) error {
	for _, user := range members {
		devices, err := lc.Store.GetDevices(ctx, user)
		if err != nil {
			return err
		}
		if len(devices) == 0 {
			fetched, err := lc.Mach.FetchKeys(ctx, []id.UserID{user}, true)
			if err != nil {
				return err
			}
			devices = fetched[user]
		}
		for _, d := range devices {
			if d.DeviceID == lc.Client.DeviceID && d.UserID == lc.Client.UserID {
				continue
			}
			if err := lc.deviceTrust(ctx, d); err != nil {
				return err
			}
		}
	}
	return nil
}

// SendText sends one encrypted m.text with the given transaction ID. The
// same ID after a retry, or after a restart, reaches the room only once.
func (lc *LiveCrypto) SendText(ctx context.Context, room, body, txn string) (string, error) {
	lc.sendMu.Lock()
	defer lc.sendMu.Unlock()
	roomID := id.RoomID(room)
	if !lc.Encrypted(ctx, room) {
		return "", errors.New("refusing to send to an unencrypted room")
	}
	members, err := lc.State.GetRoomJoinedOrInvitedMembers(ctx, roomID)
	if err != nil {
		return "", err
	}
	if err := lc.checkRoomDevices(ctx, roomID, members); err != nil {
		return "", err
	}
	content := map[string]any{"msgtype": "m.text", "body": body}
	enc, err := lc.Mach.EncryptMegolmEvent(ctx, roomID, event.EventMessage, content)
	if errors.Is(err, crypto.SessionExpired) || errors.Is(err, crypto.NoGroupSession) || errors.Is(err, crypto.SessionNotShared) {
		if err := lc.Mach.ShareGroupSession(ctx, roomID, members); err != nil {
			return "", fmt.Errorf("sharing the room key: %w", err)
		}
		enc, err = lc.Mach.EncryptMegolmEvent(ctx, roomID, event.EventMessage, content)
	}
	if err != nil {
		return "", err
	}
	resp, err := lc.Client.SendMessageEvent(ctx, roomID, event.EventEncrypted, enc, mautrix.ReqSendEvent{TransactionID: txn})
	if err != nil {
		return "", err
	}
	return string(resp.EventID), nil
}
