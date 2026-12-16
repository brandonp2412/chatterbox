package chatterbox

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// fakeHomeserver serves room state and messages, and records every write.
type fakeHomeserver struct {
	mu       sync.Mutex
	state    map[string][]map[string]any
	messages map[string][]map[string]any // newest first
	members  map[string]map[string]any
	writes   []string
	status   map[string]int // "METHOD path" -> forced status
}

func (f *fakeHomeserver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.EscapedPath(), "/_matrix/client/v3/")
	path, _ = url.PathUnescape(path)
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	key := r.Method + " " + path
	if code := f.status[key]; code != 0 {
		w.WriteHeader(code)
		w.Write([]byte(`{}`))
		return
	}
	reply := func(v any) { json.NewEncoder(w).Encode(v) }
	if r.Method != http.MethodGet {
		body, _ := io.ReadAll(r.Body)
		f.writes = append(f.writes, token+" "+key+" "+string(body))
		reply(map[string]any{"event_id": "$written"})
		return
	}
	parts := strings.Split(path, "/")
	switch {
	case path == "account/whoami":
		reply(map[string]any{"user_id": "@notify:x"})
	case len(parts) == 3 && parts[0] == "rooms" && parts[2] == "state":
		reply(f.state[parts[1]])
	case len(parts) == 3 && parts[0] == "rooms" && parts[2] == "messages":
		reply(map[string]any{"chunk": f.messages[parts[1]]})
	case len(parts) == 3 && parts[0] == "rooms" && parts[2] == "joined_members":
		reply(map[string]any{"joined": f.members[parts[1]]})
	default:
		w.WriteHeader(404)
		reply(map[string]any{"errcode": "M_NOT_FOUND"})
	}
}

func stateEvent(typ, key string, content map[string]any) map[string]any {
	return map[string]any{"type": typ, "state_key": key, "content": content, "sender": "@x:x", "event_id": "$s"}
}

func marketplaceFake() *fakeHomeserver {
	bridge := map[string]any{"protocol": map[string]any{"id": "facebookgo"},
		"channel": map[string]any{"id": "123", "displayname": "Buyer · SSD"}}
	return &fakeHomeserver{
		state: map[string][]map[string]any{
			tSpace: {stateEvent("m.room.name", "", map[string]any{"name": "Marketplace"}),
				stateEvent("m.space.child", tRoom, map[string]any{"via": []any{"x"}})},
			tRoom: {stateEvent("m.space.parent", tSpace, map[string]any{}),
				stateEvent("m.bridge", "b", bridge),
				stateEvent("m.room.encryption", "", map[string]any{"algorithm": "m.megolm.v1.aes-sha2"})},
		},
		messages: map[string][]map[string]any{},
		members:  map[string]map[string]any{},
		status:   map[string]int{},
	}
}

type syncActor struct {
	mu    sync.Mutex
	calls []string
}

func (a *syncActor) add(s string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, s)
	return "$sent"
}
func (a *syncActor) SendText(room, body, txn string) (string, error) {
	return a.add("send:" + body), nil
}
func (a *syncActor) SellerPing(room, owner, ev, txn, body string) (string, error) {
	return a.add("ping:" + body), nil
}
func (a *syncActor) HandoverNotification(room, owner, txn, body string) (string, error) {
	return a.add("notify:" + body), nil
}
func (a *syncActor) snapshot() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.calls...)
}

func newTestLive(t *testing.T, fake *fakeHomeserver) (*Live, *syncActor, context.CancelFunc) {
	t.Helper()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	listings := filepath.Join(dir, "listings.json")
	raw, _ := json.Marshal(map[string]any{"fetched_at": time.Now().Unix() - 60,
		"listings": map[string]any{"SSD": map[string]any{"price_nzd": 75, "available": true}}})
	os.WriteFile(listings, raw, 0o600)
	cfg, err := ParseConfig([]byte(`{"marketplace_space_id":"` + tSpace + `","send_enabled":true,"reply_delay_seconds":0,"reply_delay_jitter_seconds":0,"self_senders":["' + tSelf + '"],
		"pickup_location":"Testville","pickup_address":"2/26 Example Road, Testville","handover_room_id":"!handover:x"}`))
	if err != nil {
		t.Fatal(err)
	}
	store := mautrix.NewMemoryStateStore()
	store.SetEncryptionEvent(context.Background(), id.RoomID(tRoom), &event.EncryptionEventContent{Algorithm: id.AlgorithmMegolmV1})
	actor := &syncActor{}
	l := &Live{
		Cfg: cfg, UserID: tUser, API: NewMatrixAPI(srv.URL, "bot", true), Seller: NewMatrixAPI(srv.URL, "bot", false),
		Notify: NewMatrixAPI(srv.URL, "notify", false), Crypto: &LiveCrypto{State: store},
		Decider: &fakeDecider{reply: "availability"}, ListingsPath: listings,
		StatePath: filepath.Join(dir, "state", "state.json"), Actor: actor,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	state, err := l.init(ctx)
	if err != nil {
		t.Fatal(err)
	}
	l.start(state)
	return l, actor, cancel
}

func buyerMessage(eventID, body string, ts int64) map[string]any {
	return map[string]any{"type": "m.room.message", "sender": tBuyer, "event_id": eventID,
		"origin_server_ts": ts, "content": map[string]any{"msgtype": "m.text", "body": body}}
}

func syncWith(t *testing.T, events ...map[string]any) *mautrix.RespSync {
	t.Helper()
	var list []*event.Event
	for _, e := range events {
		raw, _ := json.Marshal(e)
		evt := &event.Event{}
		if err := json.Unmarshal(raw, evt); err != nil {
			t.Fatal(err)
		}
		list = append(list, evt)
	}
	resp := &mautrix.RespSync{}
	resp.Rooms.Join = map[id.RoomID]*mautrix.SyncJoinedRoom{
		id.RoomID(tRoom): {Timeline: mautrix.SyncTimeline{SyncEventsList: mautrix.SyncEventsList{Events: list}}},
	}
	return resp
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestLiveRepliesToAFreshBuyerFromSync(t *testing.T) {
	fake := marketplaceFake()
	l, actor, _ := newTestLive(t, fake)
	msg := buyerMessage("$q", "Is this available?", nowMS()+500)
	fake.mu.Lock()
	fake.messages[tRoom] = []map[string]any{msg}
	fake.mu.Unlock()
	l.onSync(syncWith(t, msg))
	waitFor(t, "the reply", func() bool { return len(actor.snapshot()) > 0 })
	if calls := actor.snapshot(); len(calls) != 1 || calls[0] != "send:Yes, it's available! Are you interested?" {
		t.Fatalf("calls %v", calls)
	}
	waitFor(t, "the state file", func() bool {
		state, err := LoadStateFile(l.StatePath)
		return err == nil && state.Attempts[AttemptID(tRoom, "$q")] == "sent"
	})
	// The same event again (a repeated sync) is not answered twice.
	l.onSync(syncWith(t, msg))
	time.Sleep(200 * time.Millisecond)
	if calls := actor.snapshot(); len(calls) != 1 {
		t.Fatalf("answered twice: %v", calls)
	}
}

func TestLiveIgnoresOldAndForeignMessages(t *testing.T) {
	fake := marketplaceFake()
	l, actor, _ := newTestLive(t, fake)
	old := buyerMessage("$old", "Is this available?", nowMS()-10_000) // from before the service started
	foreign := buyerMessage("$f", "Is this available?", nowMS()+500)
	foreign["sender"] = "@someone:x"
	fake.mu.Lock()
	fake.messages[tRoom] = []map[string]any{foreign, old}
	fake.mu.Unlock()
	l.onSync(syncWith(t, old, foreign))
	time.Sleep(300 * time.Millisecond)
	if calls := actor.snapshot(); len(calls) != 0 {
		t.Fatalf("calls %v", calls)
	}
}

func TestSellerPingMatchesPython(t *testing.T) {
	fake := marketplaceFake()
	fake.members[tRoom] = map[string]any{tUser: map[string]any{}}
	fake.status["DELETE pushrules/global/override/"+tRoom] = 404
	l, _, _ := newTestLive(t, fake)
	id, err := (&LiveActor{l: l}).SellerPing(tRoom, tUser, "$buyer", "txn1", "Buyer is ready. Over to you.")
	if err != nil || id != "$written" {
		t.Fatalf("ping: %q %v", id, err)
	}
	want := []string{
		"bot POST rooms/" + tRoom + "/invite",
		"notify POST join/" + tRoom,
		"bot PUT pushrules/global/room/" + tRoom,
		"bot PUT pushrules/global/override/chatterbox.buyer_ready",
		"notify PUT rooms/" + tRoom + "/send/m.room.message/txn1",
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.writes) != len(want) {
		t.Fatalf("writes %v", fake.writes)
	}
	for i, w := range want {
		if !strings.HasPrefix(fake.writes[i], w+" ") {
			t.Fatalf("write %d: got %q want %q", i, fake.writes[i], w)
		}
	}
	var notice map[string]any
	json.Unmarshal([]byte(strings.SplitN(fake.writes[4], " ", 4)[3]), &notice)
	reply := mapOf(mapOf(notice["m.relates_to"])["m.in_reply_to"])["event_id"]
	if notice["msgtype"] != "m.notice" || notice[BuyerReadyKey] != true || reply != "$buyer" {
		t.Fatalf("notice %v", notice)
	}
}

func TestHandoverNotificationChecksTheRoom(t *testing.T) {
	fake := marketplaceFake()
	room := "!handover:x"
	fake.state[room] = []map[string]any{
		stateEvent("m.room.member", tUser, map[string]any{"membership": "join"}),
		stateEvent("m.room.member", "@notify:x", map[string]any{"membership": "join"}),
		stateEvent("m.room.join_rules", "", map[string]any{"join_rule": "invite"}),
	}
	l, _, _ := newTestLive(t, fake)
	actor := &LiveActor{l: l}
	if _, err := actor.HandoverNotification(room, tUser, "t1", "Over to you"); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	if len(fake.writes) != 1 || !strings.HasPrefix(fake.writes[0], "notify PUT rooms/"+room+"/send/m.room.message/t1 ") {
		t.Fatalf("writes %v", fake.writes)
	}
	fake.state[room] = append(fake.state[room], stateEvent("m.room.member", "@stranger:x", map[string]any{"membership": "join"}))
	fake.mu.Unlock()
	if _, err := actor.HandoverNotification(room, tUser, "t2", "Over to you"); err == nil {
		t.Fatal("sent to a room with a third member")
	}
}
