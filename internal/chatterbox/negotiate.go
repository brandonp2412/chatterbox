package chatterbox

import (
	"fmt"
	"regexp"
	"strings"
)

// Negotiation is where haggling stands in one chat, for a listing with a
// secret floor. Ask is the bot's standing price in dollars (the listed price
// until it counters), BuyerBest the highest amount the buyer has offered, in
// cents. It is saved only once a reply that changes it has been sent.
type Negotiation struct {
	Ask       int `json:"ask"`
	BuyerBest int `json:"buyer_best_cents,omitempty"`
	Counters  int `json:"counters,omitempty"`
	Holds     int `json:"holds,omitempty"`
	Invites   int `json:"invites,omitempty"`
}

var (
	// A request for a lower price that names no amount.
	discountAsk = regexp.MustCompile(`(?i)\b(lowest|best price|last price|final price|bottom price|rock bottom|discount\w*|negotiable|nego|neg|flexible on (the )?price|price flexible|any less|go lower|go down|come down|cheaper|reduce\w*|better price|best you can|how low|lower price|ono|o\.n\.o)\b`)
	// A short yes to the bot's counter.
	acceptWords = regexp.MustCompile(`(?i)^\W*(ok(ay)?|k|deal|yes|yep|yeah|yup|sure|sounds good|done|agreed|perfect|great|cool|works( for me)?|that works|i'?ll take it|i will take it|let'?s do it|lets do it)\b`)
)

// MaxCounters is how many times the bot comes down before it takes the
// buyer's best offer at or above the floor.
const MaxCounters = 3

// negotiationStep is the rounding for counters, so they look like a person's.
func negotiationStep(price int) int {
	switch {
	case price < 50:
		return 1
	case price < 200:
		return 5
	case price < 1000:
		return 10
	}
	return 25
}

func roundUp(v, step int) int {
	if r := v % step; r != 0 {
		return v + step - r
	}
	return v
}

// Negotiation replies.
const (
	OfferInviteText      = "I'm open to reasonable offers. What were you thinking?"
	OfferInviteAgainText = "Happy to consider an offer, but I'd need a number from you. What would you pay?"
)

func CounterText(first bool, ask int) string {
	if first {
		return fmt.Sprintf("Thanks for the offer! I could do $%d.", ask)
	}
	return fmt.Sprintf("I can come down to $%d.", ask)
}

func FloorCounterText(floor int) string { return fmt.Sprintf("The lowest I can go is $%d.", floor) }

func HoldText(ask int, countered bool) string {
	if countered {
		return fmt.Sprintf("I've already come down to $%d, so that's the best I can do.", ask)
	}
	return fmt.Sprintf("Sorry, $%d is the best I can do.", ask)
}

func AcceptCounterText(ask int) string { return fmt.Sprintf("Great, $%d it is!", ask) }

// plausibleOffers drops numbers too small to be an offer for this listing,
// like "pick up at 3" or "just need 1".
func plausibleOffers(body string, price int) []Offer {
	var out []Offer
	for _, a := range OfferAmounts(body) {
		if a.Cents*10 >= price*100 {
			out = append(out, a)
		}
	}
	return out
}

// Negotiate decides the bot's next move in a haggle over a listing with
// price P and secret floor F (0 < F < P). It never comes down unless the
// buyer moved up first, never shows the floor before it has to, and only
// closes at or above it. Accepted deals hand the chat over; nothing else
// pings the seller. The Choice carries the state to save once it is sent.
func Negotiate(price, floor int, prev *Negotiation, body, pickup string, handover bool) *Choice {
	n := Negotiation{Ask: price}
	if prev != nil {
		n = *prev
	}
	if n.Ask <= 0 || n.Ask > price {
		n.Ask = price
	}
	if n.Ask < floor {
		n.Ask = floor
	}
	countered := n.Ask < price
	mk := func(key, text string) *Choice {
		next := n
		return &Choice{Key: key, Body: text, Neg: &next}
	}
	accept := func(o Offer) *Choice {
		n.BuyerBest = max(n.BuyerBest, o.Cents)
		if ConditionalOffer(body) {
			return mk("conditional_offer", ConditionalOfferText(o, body, pickup))
		}
		c := mk("accept_offer", AcceptOfferText(o))
		c.ThenHandover, c.Agreed = handover, o.Text
		return c
	}

	amounts := plausibleOffers(body, price)
	if len(amounts) == 0 {
		if countered && acceptWords.MatchString(body) {
			c := mk("accept_offer", AcceptCounterText(n.Ask))
			c.ThenHandover, c.Agreed = handover, fmt.Sprintf("$%d", n.Ask)
			return c
		}
		if len(OfferAmounts(body)) == 0 && strings.ContainsAny(body, "0123456789") && !discountAsk.MatchString(body) {
			// A number we could not read may be a good offer: ask rather than guess.
			return mk("offer_unclear", UnclearOfferText)
		}
		// "Lowest?" without a number: never bid against ourselves.
		if countered || n.BuyerBest > 0 {
			n.Holds++
			return mk("hold_offer", HoldText(n.Ask, countered))
		}
		n.Invites++
		if n.Invites > 1 {
			return mk("offer_invite", OfferInviteAgainText)
		}
		return mk("offer_invite", OfferInviteText)
	}
	best := amounts[0]
	for _, a := range amounts[1:] {
		if a.Cents > best.Cents {
			best = a
		}
	}
	x := best.Cents
	if x >= n.Ask*100 {
		return accept(best)
	}
	if x <= n.BuyerBest && n.Counters > 0 {
		// Same or lower offer again: stand still. Take it the second time
		// if it clears the floor, rather than lose the sale.
		if x >= floor*100 && n.Holds > 0 {
			return accept(best)
		}
		n.Holds++
		if n.Ask == floor {
			return mk("hold_offer", FloorFirmText(floor))
		}
		return mk("hold_offer", HoldText(n.Ask, countered))
	}
	n.BuyerBest = x
	step := negotiationStep(price)
	if x >= floor*100 && n.Counters >= MaxCounters {
		return accept(best)
	}
	var target int
	switch {
	case x >= floor*100:
		target = (n.Ask*100 + x) / 200 // split the difference
	case x < (2*floor-price)*100:
		target = n.Ask - (n.Ask-floor)/5 // lowball: a small step only
	default:
		target = n.Ask - (n.Ask-floor)/3
	}
	c := roundUp(target, step)
	if c >= n.Ask {
		c = n.Ask - step
	}
	if c < floor {
		c = floor
	}
	if x >= floor*100 && c*100-x <= step*100 {
		return accept(best) // close enough: take it
	}
	if c >= n.Ask {
		n.Holds++ // already at the floor
		return mk("hold_offer", FloorFirmText(floor))
	}
	first := n.Counters == 0
	n.Ask, n.Counters = c, n.Counters+1
	if c == floor {
		return mk("counter_offer", FloorCounterText(floor))
	}
	return mk("counter_offer", CounterText(first, c))
}
