package chatterbox

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseOffer(t *testing.T) {
	cases := []struct {
		body     string
		cents    int
		ok, many bool
	}{
		{"do 50", 5000, true, false},
		{"Would you take $60?", 6000, true, false},
		{"60 cash today", 6000, true, false},
		{"$49.50?", 4950, true, false},
		{"I can do 1,200", 120000, true, false},
		{"Can you do a better price?", 0, false, false},
		{"I can come between 12:15 to 1:00pm", 0, false, false},
		{"pick up at 5pm, 60 ok?", 6000, true, false},
		{"is the 500GB one 60?", 6000, true, false},
		{"60 or 65?", 0, false, true},
		{"$60, can come at 3", 6000, true, false},
		{"50 in cash", 5000, true, false},
		{"Dan offered you NZ$45", 4500, true, false},
		{"model x45, v2", 0, false, false},
	}
	for _, c := range cases {
		o, ok, many := ParseOffer(c.body)
		if ok != c.ok || many != c.many || (ok && o.Cents != c.cents) {
			t.Errorf("%q: got %+v ok=%v many=%v", c.body, o, ok, many)
		}
	}
	if !ConditionalOffer("Can you ship to Tauranga for $50 total") || !ConditionalOffer("60 for both?") || ConditionalOffer("do 60?") {
		t.Error("conditional offers")
	}
}

func floorHarness(t *testing.T, floor int) (*harness, *FloorStore) {
	h := newHarness(t, true, nil)
	h.decider.reply = "decline_offer"
	fs, err := LoadFloors(filepath.Join(t.TempDir(), "floors.json"))
	if err != nil {
		t.Fatal(err)
	}
	if floor > 0 {
		if err := fs.Set("SSD", floor); err != nil {
			t.Fatal(err)
		}
	}
	h.bot.Floors = fs.Get
	return h, fs
}

func TestOfferAtOrAboveFloorIsAcceptedAndHandedOver(t *testing.T) {
	h, _ := floorHarness(t, 60)
	out, err := h.bot.HandleEvent(tRoom, h.buyer("$o", "Would you do 65?", 1000), false)
	if err != nil || out.Action != "reply" || out.Key != "accept_offer" || out.FloorFrom != "decline_offer" {
		t.Fatalf("got %+v %v", out, err)
	}
	got := strings.Join(h.actor.calls, "|")
	if !strings.HasPrefix(got, "send:Yes, $65 works for me!|send:") || !strings.Contains(got, "ping:Buyer agreed to $65, listed at $75.") {
		t.Fatalf("calls %v", h.actor.calls)
	}
	if hd := h.bot.State.Handovers[tRoom]; hd == nil || hd.Agreed != "$65" {
		t.Fatalf("handover %+v", hd)
	}
}

func TestLowOffersStayWithTheBot(t *testing.T) {
	h, _ := floorHarness(t, 60)
	ago := int64(10_000)
	say := func(id, body, key, text string) {
		t.Helper()
		out, _ := h.bot.HandleEvent(tRoom, h.buyer(id, body, ago), false)
		if out.Key != key || out.Body != text {
			t.Fatalf("%q: got %+v", body, out)
		}
		if strings.Contains(strings.Join(h.actor.calls, "|"), "ping:") != (key == "accept_offer") {
			t.Fatalf("%q: ping mismatch %v", body, h.actor.calls)
		}
		h.tl.add(tRoom, "$sent"+id, tSelf, out.Body, h.now.UnixMilli()-ago+100)
		h.bot.State.BotEchoes["$sent"+id] = 1
		ago -= 1000
	}
	say("$a", "do 50", "counter_offer", "Thanks for the offer! I could do $70.")
	say("$b", "55?", "counter_offer", "I can come down to $65.")
	say("$c", "55 final", "hold_offer", "I've already come down to $65, so that's the best I can do.")
	say("$d", "what's your lowest", "hold_offer", "I've already come down to $65, so that's the best I can do.")
	say("$e", "62?", "accept_offer", "Yes, $62 works for me!")
	if hd := h.bot.State.Handovers[tRoom]; hd == nil || hd.Agreed != "$62" {
		t.Fatalf("handover %+v", hd)
	}
	for _, body := range []string{"20 for 1. Just need 1", "50 if you can deliver", "50 or 55?"} {
		h, _ := floorHarness(t, 60)
		if out, _ := h.bot.HandleEvent(tRoom, h.buyer("$l", body, 1000), false); out.Key != "counter_offer" {
			t.Errorf("%q: got %+v", body, out)
		}
	}
}

func TestOffersAtOrAboveFloorGetTheBestPrice(t *testing.T) {
	cases := []struct{ body, key, text string }{
		{"65 if you can deliver", "conditional_offer", "$65 works for me, but it's pickup only, in Testville."},
		{"swap for my 256GB plus $65?", "conditional_offer", "$65 works for me, but no swaps. ASB bank transfer is preferred, cash is fine too."},
		{"65 for both?", "conditional_offer", "$65 works for me, for just what's in the listing."},
		{"55 or 65?", "accept_offer", "Yes, $65 works for me!"},
		{"would you take 90", "accept_offer", "Yes, $90 works for me!"},
		{"can do 6o", "offer_unclear", "Sorry, what price were you thinking?"},
		{"Best price?", "offer_invite", "I'm open to reasonable offers. What were you thinking?"},
	}
	for _, c := range cases {
		h, _ := floorHarness(t, 60)
		out, _ := h.bot.HandleEvent(tRoom, h.buyer("$c", c.body, 1000), false)
		if out.Key != c.key || out.Body != c.text {
			t.Errorf("%q: got %+v", c.body, out)
		}
		pinged := strings.Contains(strings.Join(h.actor.calls, "|"), "ping:")
		if pinged != (c.key == "accept_offer") {
			t.Errorf("%q: pinged=%v %v", c.body, pinged, h.actor.calls)
		}
	}
}

func TestNoFloorKeepsTheFirmReply(t *testing.T) {
	h, _ := floorHarness(t, 0)
	out, _ := h.bot.HandleEvent(tRoom, h.buyer("$o", "do 50", 1000), false)
	if out.Key != "decline_offer" || out.FloorFrom != "" || out.Body != "Thanks for the offer! I'm sticking with $75 for now." {
		t.Fatalf("got %+v", out)
	}
}

func TestControlRoomCommands(t *testing.T) {
	dir := t.TempDir()
	listings := filepath.Join(dir, "listings.json")
	raw, _ := json.Marshal(map[string]any{"fetched_at": 1, "listings": map[string]any{
		"Samsung 1TB SSD":   map[string]any{"price_nzd": 75, "available": true},
		"Crucial 16GB RAM":  map[string]any{"price_nzd": 50, "available": true},
		"Crucial 8GB RAM":   map[string]any{"price_nzd": 30, "available": false},
		"Galago Pro laptop": map[string]any{"price_nzd": 599, "available": true},
	}})
	_ = os.WriteFile(listings, raw, 0o600)
	fs, _ := LoadFloors(filepath.Join(dir, "floors.json"))
	c := &ControlRoom{Floors: fs, ListingsPath: listings}
	check := func(cmd, want string) {
		t.Helper()
		if got := c.HandleCommand(cmd); !strings.Contains(got, want) {
			t.Errorf("%q: got %q, want %q", cmd, got, want)
		}
	}
	check("floor ssd 60", "Samsung 1TB SSD: floor $60 (listed at $75).")
	check("Floor crucial ram $40", "Crucial 16GB RAM: floor $40") // the 8GB one is sold
	check("floor ssd 80", "has to be below that")
	check("floor nothing 5", "couldn't find")
	check("floors", "• Samsung 1TB SSD: $75, floor $60")
	check("floors", "• Galago Pro laptop: $599, no floor")
	check("floor ssd off", "Removed the floor for Samsung 1TB SSD")
	check("floor ssd off", "has no floor")
	check("hello", "help")
	again, _ := LoadFloors(filepath.Join(dir, "floors.json"))
	if f, ok := again.Get("Crucial 16GB RAM"); !ok || f != 40 {
		t.Fatalf("floors not saved: %v", again.All())
	}
}

func TestControlClientCanOnlyPostNoticesToItsRoom(t *testing.T) {
	api := NewControlAPI("http://127.0.0.1:1", "t", "!ctl:x")
	refused := func(method, path string, content any) bool {
		return errors.Is(api.Request(method, path, content, nil), ErrReadOnly)
	}
	if !refused(http.MethodPut, RoomPath("!other:x", "send/m.room.message/1"), map[string]any{"msgtype": "m.notice"}) ||
		!refused(http.MethodPut, RoomPath("!ctl:x", "send/m.room.message/1"), map[string]any{"msgtype": "m.text"}) ||
		!refused(http.MethodPut, RoomPath("!ctl:x", "state/m.room.name/"), map[string]any{"msgtype": "m.notice"}) ||
		!refused(http.MethodPost, RoomPath("!ctl:x", "leave"), nil) {
		t.Fatal("control client wrote outside its notices")
	}
	if refused(http.MethodPut, RoomPath("!ctl:x", "send/m.room.message/1"), map[string]any{"msgtype": "m.notice"}) {
		t.Fatal("control client could not post a notice")
	}
	ro := NewMatrixAPI("http://127.0.0.1:1", "t", true)
	if !errors.Is(ro.Request(http.MethodPut, RoomPath("!ctl:x", "send/m.room.message/1"),
		map[string]any{"msgtype": "m.notice"}, nil), ErrReadOnly) {
		t.Fatal("read-only client is not read-only")
	}
}
