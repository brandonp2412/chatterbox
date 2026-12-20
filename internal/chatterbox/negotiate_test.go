package chatterbox

import (
	"strings"
	"testing"
)

// Kavi asked "What's you last price is any discount" then "?" two seconds
// later. Only "?" was handled, so Glide saw a bare "?" and stayed quiet.
func TestSplitDiscountQuestionGetsAnInvite(t *testing.T) {
	h, _ := floorHarness(t, 60)
	h.decider.reply = "no_reply"
	h.tl.add(tRoom, "$hi", tBuyer, "Hi, is this available?", h.now.UnixMilli()-200_000)
	h.tl.add(tRoom, "$yes", tSelf, "Yes, it's available! Are you interested?", h.now.UnixMilli()-150_000)
	h.bot.State.BotEchoes["$yes"] = 1
	h.buyer("$q", "What's you last price is any discount", 4000)
	out, err := h.bot.HandleEvent(tRoom, h.buyer("$?", "?", 2000), false)
	if err != nil || out.Key != "offer_invite" || out.Body != OfferInviteText || out.FloorFrom != "no_reply" {
		t.Fatalf("got %+v %v", out, err)
	}
	if h.decider.latest != "What's you last price is any discount\n?" {
		t.Fatalf("Glide saw %q", h.decider.latest)
	}
	if strings.Contains(strings.Join(h.actor.calls, "|"), "ping:") {
		t.Fatalf("pinged %v", h.actor.calls)
	}
}

func TestBurstStopsAtTheSellersReply(t *testing.T) {
	h := newHarness(t, true, nil)
	h.buyer("$old", "is it available", 60_000)
	h.tl.add(tRoom, "$r", tSelf, "Yes, it's available! Are you interested?", h.now.UnixMilli()-50_000)
	h.bot.State.BotEchoes["$r"] = 1
	h.buyer("$a", "where is pickup", 3000)
	h.bot.HandleEvent(tRoom, h.buyer("$b", "?", 2000), false)
	if h.decider.latest != "where is pickup\n?" {
		t.Fatalf("Glide saw %q", h.decider.latest)
	}
}

func TestNoNumberNeverGetsADiscount(t *testing.T) {
	n := Negotiate(599, 460, nil, "lowest?", "", true)
	if n.Key != "offer_invite" || n.Body != OfferInviteText {
		t.Fatalf("first: %+v", n)
	}
	n = Negotiate(599, 460, n.Neg, "just tell me your lowest", "", true)
	if n.Key != "offer_invite" || n.Body != OfferInviteAgainText || n.Neg.Ask != 599 {
		t.Fatalf("again: %+v", n)
	}
	if strings.Contains(n.Body, "460") {
		t.Fatal("leaked the floor")
	}
}

func TestHaggleDownTowardsTheFloor(t *testing.T) {
	steps := []struct{ body, key, text string }{
		{"400?", "counter_offer", "Thanks for the offer! I could do $560."},
		{"best price?", "hold_offer", "I've already come down to $560, so that's the best I can do."},
		{"450", "counter_offer", "I can come down to $530."},
		{"480", "counter_offer", "I can come down to $510."},
		{"500 cash", "accept_offer", "Yes, $500 works for me!"},
	}
	var n *Negotiation
	for _, s := range steps {
		c := Negotiate(599, 460, n, s.body, "", true)
		if c.Key != s.key || c.Body != s.text {
			t.Fatalf("%q: got %+v", s.body, c)
		}
		if c.Neg.Ask < 460 {
			t.Fatalf("%q: went under the floor: %+v", s.body, c.Neg)
		}
		n = c.Neg
	}
}

func TestCountersNeverGoUnderTheFloor(t *testing.T) {
	var n *Negotiation
	for _, body := range []string{"100", "200", "300", "400", "440", "450", "455", "456", "457"} {
		c := Negotiate(599, 460, n, body, "", true)
		if c.Key == "accept_offer" || c.Neg.Ask < 460 {
			t.Fatalf("%q: %+v %+v", body, c, c.Neg)
		}
		n = c.Neg
	}
	if n.Ask != 460 {
		t.Fatalf("ended at %d", n.Ask)
	}
	if c := Negotiate(599, 460, n, "455 final", "", true); c.Body != FloorFirmText(460) {
		t.Fatalf("at floor: %+v", c)
	}
}

func TestOkayAcceptsTheCounter(t *testing.T) {
	c := Negotiate(599, 460, nil, "450", "", true)
	c = Negotiate(599, 460, c.Neg, "ok deal", "", true)
	if c.Key != "accept_offer" || c.Body != "Great, $560 it is!" || c.Agreed != "$560" || !c.ThenHandover {
		t.Fatalf("got %+v", c)
	}
}

func TestPickupAfterCounterIsAClosedDeal(t *testing.T) {
	h, _ := floorHarness(t, 60)
	h.bot.State.Negotiations[tRoom] = &Negotiation{Ask: 70, BuyerBest: 5000, Counters: 1}
	h.decider.reply, h.decider.handover = "no_reply", "notify"
	out, _ := h.bot.HandleEvent(tRoom, h.buyer("$p", "can I grab it tonight at 6?", 1000), false)
	if out.Key != "accept_offer" || out.Body != "Great, $70 it is!" {
		t.Fatalf("got %+v", out)
	}
	if hd := h.bot.State.Handovers[tRoom]; hd == nil || hd.Agreed != "$70" {
		t.Fatalf("handover %+v", hd)
	}
}

func TestNegotiationIsSavedOnlyWhenSent(t *testing.T) {
	h, _ := floorHarness(t, 60)
	out, _ := h.bot.Handle(tRoom, h.buyer("$d", "do 50", 1000), HandleOpts{DryRun: true})
	if out.Action != "would_reply" || h.bot.State.Negotiations[tRoom] != nil {
		t.Fatalf("dry run saved: %+v %+v", out, h.bot.State.Negotiations)
	}
	h.bot.HandleEvent(tRoom, h.buyer("$e", "do 50", 900), false)
	if n := h.bot.State.Negotiations[tRoom]; n == nil || n.Ask != 70 {
		t.Fatalf("not saved: %+v", n)
	}
	if n := h.bot.State.Clone().Negotiations[tRoom]; n == nil || n.Ask != 70 {
		t.Fatal("negotiation lost in state round trip")
	}
}
