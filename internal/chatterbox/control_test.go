package chatterbox

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestControlRoomPollAnswersOwnerCommandsOnce(t *testing.T) {
	now := time.Now().UnixMilli()
	var mu sync.Mutex
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/messages"):
			_ = json.NewEncoder(w).Encode(map[string]any{"chunk": []map[string]any{ // newest first
				{"type": "m.room.message", "sender": "@stranger:x", "event_id": "$s", "origin_server_ts": now + 3,
					"content": map[string]any{"msgtype": "m.text", "body": "floor ssd 1"}},
				{"type": "m.room.message", "sender": "@me:x", "event_id": "$n", "origin_server_ts": now + 2,
					"content": map[string]any{"msgtype": "m.notice", "body": "an earlier answer"}},
				{"type": "m.room.message", "sender": "@me:x", "event_id": "$c", "origin_server_ts": now + 1,
					"content": map[string]any{"msgtype": "m.text", "body": "floor ssd 60"}},
				{"type": "m.room.message", "sender": "@me:x", "event_id": "$old", "origin_server_ts": now - 60000,
					"content": map[string]any{"msgtype": "m.text", "body": "floor ssd 10"}},
			}})
		case r.Method == http.MethodPut:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			sent = append(sent, body["msgtype"].(string)+":"+body["body"].(string))
			mu.Unlock()
			_, _ = io.WriteString(w, `{"event_id":"$ok"}`)
		default:
			http.Error(w, "unexpected", 400)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	listings := filepath.Join(dir, "listings.json")
	_ = os.WriteFile(listings, []byte(`{"fetched_at":1,"listings":{"SSD":{"price_nzd":75,"available":true}}}`), 0o600)
	fs, _ := LoadFloors(filepath.Join(dir, "floors.json"))
	c := &ControlRoom{RoomID: "!ctl:x", API: NewControlAPI(srv.URL, "t", "!ctl:x"), Floors: fs, ListingsPath: listings,
		Owners: map[string]bool{"@me:x": true}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		seen: map[string]bool{}, since: now}
	c.Poll()
	c.Poll()
	if len(sent) != 1 || sent[0] != "m.notice:SSD: floor $60 (listed at $75)." {
		t.Fatalf("sent %v", sent)
	}
	if f, _ := fs.Get("SSD"); f != 60 {
		t.Fatalf("floor %d", f)
	}
}
