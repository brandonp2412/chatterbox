package chatterbox

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"maunium.net/go/mautrix/crypto/backup"
	"maunium.net/go/mautrix/crypto/goolm/session"
	"maunium.net/go/mautrix/crypto/utils"
)

// ReadEnv mirrors read_env.
func ReadEnv(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("Matrix session environment file is missing")
	}
	defer f.Close()
	values := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || !strings.Contains(line, "=") {
			continue
		}
		key, value, _ := strings.Cut(line, "=")
		values[key] = strings.Trim(strings.Trim(strings.TrimSpace(value), `"`), "'")
	}
	return values, sc.Err()
}

// RawEvent is an event envelope as returned by /messages or /event.
type RawEvent struct {
	Type           string         `json:"type"`
	Sender         string         `json:"sender"`
	EventID        string         `json:"event_id"`
	OriginServerTS int64          `json:"origin_server_ts"`
	StateKey       *string        `json:"state_key,omitempty"`
	Content        map[string]any `json:"content"`
}

// TextEvent is a decrypted m.text message (nio RoomMessageText).
type TextEvent struct {
	EventID        string
	Sender         string
	Body           string
	OriginServerTS int64
	RelatesTo      bool
}

func isMessageType(t string) bool { return t == "m.room.message" || t == "m.room.encrypted" }

// HTTPError is a non-2xx Matrix response.
type HTTPError struct {
	Code int
	Body string
}

func (e *HTTPError) Error() string { return fmt.Sprintf("matrix HTTP %d", e.Code) }

// MatrixAPI is a plain client-server API client. With ReadOnly set it refuses
// every method but GET, so the shadow can never change anything on Matrix.
type MatrixAPI struct {
	Homeserver string
	Token      string
	ReadOnly   bool
	// NoticeRoom, with ReadOnly, is the one room a read-only client may post
	// notices to (the floor price control room). The shadow's client has none.
	NoticeRoom string
	Client     *http.Client
}

func NewMatrixAPI(homeserver, token string, readOnly bool) *MatrixAPI {
	return &MatrixAPI{Homeserver: strings.TrimRight(homeserver, "/"), Token: token, ReadOnly: readOnly,
		Client: &http.Client{Timeout: 20 * time.Second}}
}

var ErrReadOnly = errors.New("refusing a Matrix write in shadow mode")

func (a *MatrixAPI) Request(method, path string, content any, out any) error {
	if a.ReadOnly && method != http.MethodGet {
		notice := a.NoticeRoom != "" && method == http.MethodPut &&
			strings.HasPrefix(path, RoomPath(a.NoticeRoom, "send/m.room.message/"))
		if m, ok := content.(map[string]any); !notice || !ok || m["msgtype"] != "m.notice" {
			return ErrReadOnly
		}
	}
	var body io.Reader
	if content != nil {
		raw, err := json.Marshal(content)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, a.Homeserver+"/_matrix/client/v3/"+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &HTTPError{Code: resp.StatusCode, Body: string(raw)}
	}
	if out == nil {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(out)
}

func RoomPath(room, suffix string) string { return "rooms/" + url.PathEscape(room) + "/" + suffix }

func (a *MatrixAPI) State(room string) ([]StateEvent, error) {
	var out []StateEvent
	err := a.Request(http.MethodGet, RoomPath(room, "state"), nil, &out)
	return out, err
}

// Messages returns event envelopes, newest first, and the next cursor.
func (a *MatrixAPI) Messages(room string, limit int, from string) ([]RawEvent, string, error) {
	suffix := fmt.Sprintf("messages?dir=b&limit=%d", limit)
	if from != "" {
		suffix += "&from=" + url.QueryEscape(from)
	}
	var out struct {
		Chunk []RawEvent `json:"chunk"`
		End   string     `json:"end"`
	}
	err := a.Request(http.MethodGet, RoomPath(room, suffix), nil, &out)
	return out.Chunk, out.End, err
}

// FilteredMessages is /messages with a type filter, like nio room_messages.
func (a *MatrixAPI) FilteredMessages(room string, limit int, types []string) ([]RawEvent, error) {
	suffix := fmt.Sprintf("messages?dir=b&limit=%d", limit)
	if len(types) > 0 {
		filter, _ := json.Marshal(map[string]any{"types": types})
		suffix += "&filter=" + url.QueryEscape(string(filter))
	}
	var out struct {
		Chunk []RawEvent `json:"chunk"`
	}
	err := a.Request(http.MethodGet, RoomPath(room, suffix), nil, &out)
	return out.Chunk, err
}

func (a *MatrixAPI) Event(room, eventID string) (RawEvent, error) {
	var out RawEvent
	err := a.Request(http.MethodGet, RoomPath(room, "event/"+url.PathEscape(eventID)), nil, &out)
	return out, err
}

// BackupDecryptor decrypts Megolm events with keys from the server key
// backup only. It never uploads keys or talks to other devices.
type BackupDecryptor struct {
	API     *MatrixAPI
	key     *backup.MegolmBackupKey
	version string
	mu      sync.Mutex
	cache   map[string]*backupSession
}

type backupSession struct {
	session   *session.MegolmInboundSession
	senderKey string
}

func NewBackupDecryptor(api *MatrixAPI, recoveryKey string) (*BackupDecryptor, error) {
	raw := utils.DecodeBase58RecoveryKey(strings.TrimSpace(recoveryKey))
	if raw == nil {
		return nil, errors.New("invalid recovery key")
	}
	key, err := backup.MegolmBackupKeyFromBytes(raw)
	if err != nil {
		return nil, err
	}
	d := &BackupDecryptor{API: api, key: key, cache: map[string]*backupSession{}}
	return d, d.checkVersion()
}

func (d *BackupDecryptor) checkVersion() error {
	var version struct {
		Algorithm string `json:"algorithm"`
		Version   string `json:"version"`
		AuthData  struct {
			PublicKey string `json:"public_key"`
		} `json:"auth_data"`
	}
	if err := d.API.Request(http.MethodGet, "room_keys/version", nil, &version); err != nil {
		return err
	}
	pub := base64.RawStdEncoding.EncodeToString(d.key.PublicKey().Bytes())
	if version.Algorithm != "m.megolm_backup.v1.curve25519-aes-sha2" || version.AuthData.PublicKey != pub {
		return errors.New("backup identity mismatch")
	}
	d.version = version.Version
	return nil
}

// ErrNoKey means the backup does not (yet) hold the event's session.
var ErrNoKey = errors.New("room key not in backup")

func (d *BackupDecryptor) sessionFor(room, sessionID, senderKey string) (*backupSession, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s := d.cache[room+"|"+sessionID]; s != nil {
		return s, nil
	}
	var data struct {
		SessionData backup.EncryptedSessionData[backup.MegolmSessionData] `json:"session_data"`
	}
	path := "room_keys/keys/" + url.PathEscape(room) + "/" + url.PathEscape(sessionID) + "?version=" + url.QueryEscape(d.version)
	if err := d.API.Request(http.MethodGet, path, nil, &data); err != nil {
		var httpErr *HTTPError
		if errors.As(err, &httpErr) && httpErr.Code == 404 {
			return nil, ErrNoKey
		}
		return nil, err
	}
	record, err := data.SessionData.Decrypt(d.key)
	if err != nil {
		return nil, err
	}
	if string(record.SenderKey) != senderKey {
		return nil, errors.New("backup sender mismatch")
	}
	s, err := session.NewMegolmInboundSessionFromExport([]byte(record.SessionKey))
	if err != nil {
		return nil, err
	}
	if string(s.ID()) != sessionID {
		return nil, errors.New("backup session mismatch")
	}
	entry := &backupSession{session: s, senderKey: senderKey}
	d.cache[room+"|"+sessionID] = entry
	return entry, nil
}

// Decrypt returns the m.text message inside an encrypted envelope, nil if it
// is some other kind of message, or an error if it cannot be decrypted.
func (d *BackupDecryptor) Decrypt(room string, raw RawEvent) (*TextEvent, error) {
	if raw.Type == "m.room.message" {
		return textFromContent(raw, raw.Content), nil
	}
	if raw.Type != "m.room.encrypted" {
		return nil, nil
	}
	algorithm, _ := raw.Content["algorithm"].(string)
	sessionID, _ := raw.Content["session_id"].(string)
	senderKey, _ := raw.Content["sender_key"].(string)
	ciphertext, _ := raw.Content["ciphertext"].(string)
	if algorithm != "m.megolm.v1.aes-sha2" || sessionID == "" || ciphertext == "" {
		return nil, errors.New("not a megolm event")
	}
	s, err := d.sessionFor(room, sessionID, senderKey)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	plain, _, err := s.session.Decrypt([]byte(ciphertext))
	d.mu.Unlock()
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Type    string         `json:"type"`
		RoomID  string         `json:"room_id"`
		Content map[string]any `json:"content"`
	}
	dec := json.NewDecoder(bytes.NewReader(plain))
	dec.UseNumber()
	if err := dec.Decode(&parsed); err != nil {
		return nil, err
	}
	if parsed.RoomID != room {
		return nil, errors.New("decrypted room mismatch")
	}
	if parsed.Type != "m.room.message" || parsed.Content == nil {
		return nil, nil
	}
	if _, ok := parsed.Content["m.relates_to"]; !ok {
		if rel, ok := raw.Content["m.relates_to"]; ok {
			parsed.Content["m.relates_to"] = rel
		}
	}
	return textFromContent(raw, parsed.Content), nil
}

func textFromContent(raw RawEvent, content map[string]any) *TextEvent {
	if content["msgtype"] != "m.text" {
		return nil
	}
	body, ok := content["body"].(string)
	if !ok {
		return nil
	}
	return &TextEvent{
		EventID: raw.EventID, Sender: raw.Sender, Body: body, OriginServerTS: raw.OriginServerTS,
		RelatesTo: truthy(content["m.relates_to"]),
	}
}
