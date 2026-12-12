package chatterbox

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	tSpace = "!space:x"
	tRoom  = "!room:x"
	tBuyer = "@facebook_42:x"
	tSelf  = "@facebook_1:x"
	tUser  = "@me:x"
)

type fakeTL struct{ events map[string][]RawEvent } // oldest first

func (f *fakeTL) newestFirst(room string) []RawEvent {
	ev := f.events[room]
	out := make([]RawEvent, len(ev))
	for i := range ev {
		out[i] = ev[len(ev)-1-i]
	}
	return out
}

func (f *fakeTL) Raw(room string, limit int, from string) ([]RawEvent, string, error) {
	all := f.newestFirst(room)
	return all[:min(limit, len(all))], "", nil
}

func (f *fakeTL) Texts(room string, limit int, filtered bool) ([]*TextEvent, error) {
	var out []*TextEvent
	all := f.newestFirst(room)
	for _, e := range all[:min(limit, len(all))] {
		if t := textFromContent(e, e.Content); t != nil {
			out = append(out, t)
		}
	}
	return out, nil
}

func (f *fakeTL) State(room string) ([]StateEvent, error) { return nil, nil }

func (f *fakeTL) add(room, id, sender, body string, ts int64) *TextEvent {
	e := RawEvent{Type: "m.room.message", Sender: sender, EventID: id, OriginServerTS: ts,
		Content: map[string]any{"msgtype": "m.text", "body": body}}
	f.events[room] = append(f.events[room], e)
	return textFromContent(e, e.Content)
}

type fakeActor struct {
	calls   []string
	failFor map[string]bool
}

func (a *fakeActor) SendText(room, body, txn string) (string, error) {
	a.calls = append(a.calls, "send:"+body)
	if a.failFor[body] {
		return "", errors.New("boom")
	}
	return "$sent-" + txn, nil
}

func (a *fakeActor) SellerPing(room, owner, buyerEvent, txn, body string) (string, error) {
	a.calls = append(a.calls, "ping:"+body)
	return "$ping", nil
}

func (a *fakeActor) HandoverNotification(handoverRoom, owner, txn, body string) (string, error) {
	a.calls = append(a.calls, "notify:"+body)
	return "$notify", nil
}

type fakeDecider struct {
	reply, handover string
	err             error
	calls           int
}

func (d *fakeDecider) Decide(payload *OMap, timeout time.Duration) (GlideResult, error) {
	d.calls++
	if d.err != nil {
		return nil, d.err
	}
	h := d.handover
	if h == "" {
		h = "quiet"
	}
	return GlideResult{"reply": {Choice: d.reply, Confidence: 0.9}, "handover": {Choice: h, Confidence: 0.9}}, nil
}

type harness struct {
	bot      *Bot
	tl       *fakeTL
	actor    *fakeActor
	decider  *fakeDecider
	now      time.Time
	listings string
}

func newHarness(t *testing.T, available bool, mutate func(*Config)) *harness {
	t.Helper()
	dir := t.TempDir()
	now := time.UnixMilli(1_800_000_000_000)
	listings := filepath.Join(dir, "listings.json")
	raw, _ := json.Marshal(map[string]any{"fetched_at": now.Unix() - 60,
		"listings": map[string]any{"SSD": map[string]any{"price_nzd": 75, "available": available}}})
	_ = os.WriteFile(listings, raw, 0o600)
	cfg, err := ParseConfig([]byte(`{"marketplace_space_id":"` + tSpace + `","send_enabled":true,"self_senders":["` + tSelf + `"],
		"pickup_location":"Testville","pickup_address":"2/26 Example Road, Testville","handover_room_id":"!handover:x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(cfg)
	}
	rooms := NewRooms()
	rooms.allowed[tRoom], rooms.encrypted[tRoom], rooms.names[tRoom] = true, true, "Buyer · SSD"
	h := &harness{tl: &fakeTL{events: map[string][]RawEvent{}}, actor: &fakeActor{failFor: map[string]bool{}},
		decider: &fakeDecider{reply: "availability"}, now: now, listings: listings}
	h.bot = &Bot{
		Cfg: cfg, UserID: tUser, SelfSenders: map[string]bool{tUser: true, tSelf: true}, TL: h.tl, Actor: h.actor,
		Decider: h.decider, Rooms: rooms, ListingsPath: listings, StartedMS: now.UnixMilli() - 3_600_000,
		Now: func() time.Time { return h.now }, ListingNow: func() time.Time { return h.now },
		Sleep: func(time.Duration) {}, VerifyLiveRoom: func(string) bool { return true },
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	h.bot.Init()
	return h
}

func (h *harness) buyer(id, body string, agoMS int64) *TextEvent {
	return h.tl.add(tRoom, id, tBuyer, body, h.now.UnixMilli()-agoMS)
}

func TestRepliesOnceToAFreshQuestion(t *testing.T) {
	h := newHarness(t, true, nil)
	ev := h.buyer("$q", "Is this available?", 2000)
	out, err := h.bot.HandleEvent(tRoom, ev, false)
	if err != nil || out.Action != "reply" || out.Key != "availability" {
		t.Fatalf("got %+v %v", out, err)
	}
	if len(h.actor.calls) != 1 || h.actor.calls[0] != "send:Yes, it's available! Are you interested?" {
		t.Fatalf("calls %v", h.actor.calls)
	}
	if h.bot.State.Attempts[AttemptID(tRoom, "$q")] != "sent" || h.bot.State.RepliesSent[tRoom][0] != "availability" {
		t.Fatalf("state %+v", h.bot.State)
	}
	out, _ = h.bot.HandleEvent(tRoom, ev, false)
	if out.Action != "none" || len(h.actor.calls) != 1 {
		t.Fatalf("duplicate handling: %+v %v", out, h.actor.calls)
	}
}

func TestNoReplyWhenListingInactiveOldOrSuperseded(t *testing.T) {
	h := newHarness(t, false, nil)
	if out, _ := h.bot.HandleEvent(tRoom, h.buyer("$a", "Available?", 1000), false); out.Action != "none" {
		t.Fatal("replied for an inactive listing")
	}
	h = newHarness(t, true, nil)
	old := h.buyer("$old", "Available?", h.bot.Cfg.ReplyAgeMS()+5000)
	if out, _ := h.bot.HandleEvent(tRoom, old, false); out.Reason != "stale" {
		t.Fatalf("old event: %+v", out)
	}
	ev := h.buyer("$b", "Available?", 5000)
	h.buyer("$c", "Hello?", 1000)
	if out, _ := h.bot.HandleEvent(tRoom, ev, false); out.Action != "none" || len(h.actor.calls) != 0 {
		t.Fatalf("replied to a superseded message: %+v", out)
	}
}

func TestSellerMessageLocksTheRoom(t *testing.T) {
	h := newHarness(t, true, func(c *Config) { c.HandoverRoomID = "" })
	h.buyer("$q", "Available?", 60000)
	mine := h.tl.add(tRoom, "$mine", tSelf, "Yes", h.now.UnixMilli()-30000)
	if out, _ := h.bot.HandleEvent(tRoom, mine, false); out.Action != "manual_room" || !h.bot.State.IsManual(tRoom) {
		t.Fatalf("got %+v", out)
	}
	ev := h.buyer("$q2", "Can I pick it up?", 1000)
	if out, _ := h.bot.HandleEvent(tRoom, ev, false); out.Action != "none" || len(h.actor.calls) != 0 {
		t.Fatalf("replied in a manual room: %+v", out)
	}
}

func TestHandoverSendsAddressBeforePing(t *testing.T) {
	h := newHarness(t, true, nil)
	h.decider.handover = "notify"
	ev := h.buyer("$ready", "I'll take it, can I come at 5?", 1000)
	out, err := h.bot.HandleEvent(tRoom, ev, false)
	if err != nil || out.Action != "handover" {
		t.Fatalf("got %+v %v", out, err)
	}
	want := []string{"send:Great! The pickup address is 2/26 Example Road, Testville.",
		"ping:Buyer is ready (listed at $75). Pickup address sent. Over to you."}
	if strings.Join(h.actor.calls, "|") != strings.Join(want, "|") {
		t.Fatalf("calls %v", h.actor.calls)
	}
	if h.bot.State.Handovers[tRoom].Address != "sent" {
		t.Fatal("address not recorded")
	}
	ev2 := h.buyer("$again", "See you then", 500)
	if out, _ := h.bot.HandleEvent(tRoom, ev2, false); out.Action != "none" || len(h.actor.calls) != 2 {
		t.Fatal("handed over twice")
	}
}

func TestFailedAddressIsNeverRetried(t *testing.T) {
	h := newHarness(t, true, nil)
	h.decider.handover = "notify"
	h.actor.failFor["Great! The pickup address is 2/26 Example Road, Testville."] = true
	ev := h.buyer("$ready", "Deal, when can I collect?", 1000)
	if _, err := h.bot.HandleEvent(tRoom, ev, false); err != nil {
		t.Fatal(err)
	}
	if h.bot.State.Handovers[tRoom].Address != "failed" ||
		h.actor.calls[1] != "ping:Buyer is ready (listed at $75). The pickup address was NOT sent. Over to you." {
		t.Fatalf("calls %v", h.actor.calls)
	}
	h.bot.State.Handovers[tRoom].NotificationEventID = ""
	if _, err := h.bot.DeliverHandover(tRoom); err != nil || len(h.actor.calls) != 3 || strings.HasPrefix(h.actor.calls[2], "send:") {
		t.Fatalf("address retried: %v", h.actor.calls)
	}
}

func TestReplyOnceAndGlideFailure(t *testing.T) {
	h := newHarness(t, true, nil)
	h.bot.State.RepliesSent[tRoom] = []string{"availability"}
	if out, _ := h.bot.HandleEvent(tRoom, h.buyer("$q", "Still available?", 1000), false); out.Action != "none" {
		t.Fatalf("repeated a reply: %+v", out)
	}
	h = newHarness(t, true, nil)
	h.decider.err = errors.New("socket gone")
	ev := h.buyer("$q", "Available?", 1000)
	if _, err := h.bot.HandleEvent(tRoom, ev, false); err == nil || h.bot.HasSeen("$q") {
		t.Fatal("a failed inference must not complete the event")
	}
}

func TestQuickResponsePromptStillLatest(t *testing.T) {
	h := newHarness(t, true, nil)
	ev := h.buyer("$q", "Is it available?", 5000)
	h.buyer("$prompt", "Send a quick response", 4000)
	if ok, _ := h.bot.IsLatestInbound(tRoom, "$q"); !ok {
		t.Fatal("bridge prompt should not supersede the question")
	}
	h.buyer("$other", "Hello??", 3000)
	if ok, _ := h.bot.IsLatestInbound(tRoom, ev.EventID); ok {
		t.Fatal("a real new message supersedes")
	}
}

func TestUnansweredAlert(t *testing.T) {
	h := newHarness(t, true, nil)
	h.bot.State.UnansweredAlertSince = h.now.UnixMilli() - 3_600_000
	h.buyer("$q", "Hi", 60_000)
	if ok, _ := h.bot.AlertIfUnanswered(tRoom, nil); ok {
		t.Fatal("alerted too early")
	}
	h.now = h.now.Add(3 * time.Minute)
	if ok, _ := h.bot.AlertIfUnanswered(tRoom, nil); !ok || h.actor.calls[0] != "ping:"+UnansweredAlertText {
		t.Fatalf("no alert: %v", h.actor.calls)
	}
	if ok, _ := h.bot.AlertIfUnanswered(tRoom, nil); ok {
		t.Fatal("alerted twice")
	}
}

func TestPythonWatcherBeforeAndOutcome(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	w := &PythonWatcher{Path: path, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	write := func(s *State) {
		if err := WriteAtomic(path, s); err != nil {
			t.Fatal(err)
		}
		if err := w.Poll(); err != nil {
			t.Fatal(err)
		}
	}
	s := NewState()
	s.RepliesSent[tRoom] = []string{"greeting"}
	write(s)
	s2 := s.Clone()
	s2.Attempts[AttemptID(tRoom, "$q")] = "started"
	write(s2)
	s3 := s2.Clone()
	s3.Attempts[AttemptID(tRoom, "$q")] = "sent"
	s3.RepliesSent[tRoom] = append(s3.RepliesSent[tRoom], "availability")
	s3.Seen = append(s3.Seen, "$q")
	write(s3)
	before := w.Before(tRoom, "$q")
	if len(before.Attempts) != 0 || len(before.RepliesSent[tRoom]) != 1 || len(before.Seen) != 0 {
		t.Fatalf("before %+v", before)
	}
	if !w.Done(tRoom, "$q") || !w.Final(tRoom, "$q") {
		t.Fatal("python finished")
	}
	got := PythonOutcome(before, w.Current(), tRoom, "$q")
	if got.Action != "reply" || got.Key != "availability" {
		t.Fatalf("outcome %+v", got)
	}
	if !SameDecision(&Outcome{Action: "reply", Key: "availability"}, got) || SameDecision(&Outcome{Action: "none"}, got) {
		t.Fatal("comparison")
	}
}

func TestShadowAPIRefusesWrites(t *testing.T) {
	api := NewMatrixAPI("http://127.0.0.1:1", "t", true)
	if err := api.Request("PUT", "rooms/x/send/m.room.message/t", map[string]any{}, nil); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("got %v", err)
	}
}
