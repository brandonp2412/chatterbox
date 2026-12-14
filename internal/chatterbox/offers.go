package chatterbox

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var (
	offerNumber = regexp.MustCompile(`(\$\s*)?(\d{1,3}(?:,\d{3})+|\d{1,6})(?:\.(\d{1,2}))?`)
	// A unit right after a number means it is not money ("5pm", "500GB").
	offerUnit = regexp.MustCompile(`(?i)^\s*(am|pm|ish|th|st|nd|rd|%|mins?|minutes?|hours?|hrs?|days?|weeks?|km|gb|tb|mb|cm|mm|kg|inch(es)?|years?|yrs?|o'?clock)`)
	// Words that make an offer conditional: a person should decide those.
	offerConditions = regexp.MustCompile(`(?i)\b(ship|shipp\w*|post|postage|posted|courier|deliver\w*|drop(\s|-)?off|swap|trade|bundle|both|include\w*|plus|together|lot|each)\b|\+|&`)
)

// Offer is a money amount a buyer named, in cents, as they wrote it.
type Offer struct {
	Cents int
	Text  string
}

func isWordByte(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// ParseOffer finds the one amount in a buyer's message. ok is false when the
// message names no amount; multiple is true when it names more than one and
// none stands out by a dollar sign.
func ParseOffer(body string) (offer Offer, ok bool, multiple bool) {
	dollar, bare := offerAmounts(body)
	pick := func(list []Offer) (Offer, bool, bool) {
		distinct := map[int]Offer{}
		for _, o := range list {
			distinct[o.Cents] = o
		}
		if len(distinct) == 1 {
			for _, o := range distinct {
				return o, true, false
			}
		}
		return Offer{}, false, len(distinct) > 1
	}
	if len(dollar) > 0 {
		return pick(dollar)
	}
	return pick(bare)
}

// OfferAmounts lists every amount a message names (the dollar ones when any have a dollar sign).
func OfferAmounts(body string) []Offer {
	dollar, bare := offerAmounts(body)
	if len(dollar) > 0 {
		return dollar
	}
	return bare
}

func offerAmounts(body string) (dollar, bare []Offer) {
	for _, m := range offerNumber.FindAllStringSubmatchIndex(body, -1) {
		start, end := m[0], m[1]
		if start > 0 {
			// "NZ$45" is money; "x45", "1.45" and "12:45" are not.
			prev := body[start-1]
			if prev == ':' || prev == '.' || (isWordByte(prev) && (m[2] < 0 || prev >= '0' && prev <= '9')) {
				continue
			}
		}
		if end < len(body) && (body[end] == ':' || isWordByte(body[end])) && !offerUnit.MatchString(body[end:]) {
			continue
		}
		if offerUnit.MatchString(body[end:]) {
			continue
		}
		whole, err := strconv.Atoi(strings.ReplaceAll(body[m[4]:m[5]], ",", ""))
		if err != nil || whole <= 0 {
			continue
		}
		cents := whole * 100
		text := "$" + strconv.Itoa(whole)
		if m[6] >= 0 {
			frac := body[m[6]:m[7]]
			if len(frac) == 1 {
				frac += "0"
			}
			c, _ := strconv.Atoi(frac)
			cents += c
			if c > 0 {
				text += "." + frac
			}
		}
		o := Offer{Cents: cents, Text: text}
		if m[2] >= 0 {
			dollar = append(dollar, o)
		} else {
			bare = append(bare, o)
		}
	}
	return dollar, bare
}

// ConditionalOffer says whether the message ties its offer to something
// else, like delivery or other items.
func ConditionalOffer(body string) bool { return offerConditions.MatchString(body) }

// AcceptOfferText and CounterOfferText are the floor-price replies.
func AcceptOfferText(o Offer) string { return fmt.Sprintf("Yes, %s works for me!", o.Text) }

func CounterOfferText(floor int) string { return fmt.Sprintf("The lowest I can do is $%d.", floor) }

func listingTitle(roomName string) string {
	_, title, _ := strings.Cut(roomName, " · ")
	return title
}

// FloorFirmText is the answer to a low offer after the bot already countered.
func FloorFirmText(floor int) string { return fmt.Sprintf("Sorry, $%d is as low as I can go.", floor) }

// UnclearOfferText asks for a clear amount instead of guessing.
const UnclearOfferText = "Sorry, what price were you thinking?"

var (
	offerDelivery = regexp.MustCompile(`(?i)\b(ship|shipp\w*|post|postage|posted|courier|deliver\w*|drop(\s|-)?off)\b`)
	offerSwap     = regexp.MustCompile(`(?i)\b(swap\w*|trade\w*)\b`)
)

// ConditionalOfferText takes the amount but drops the buyer's condition,
// so the seller nets the full offer.
func ConditionalOfferText(o Offer, body, pickup string) string {
	switch {
	case offerDelivery.MatchString(body):
		if pickup != "" {
			return fmt.Sprintf("%s works for me, but it's pickup only, in %s.", o.Text, pickup)
		}
		return fmt.Sprintf("%s works for me, but it's pickup only.", o.Text)
	case offerSwap.MatchString(body):
		return fmt.Sprintf("%s works for me, but no swaps. ASB bank transfer is preferred, cash is fine too.", o.Text)
	}
	return fmt.Sprintf("%s works for me, for just what's in the listing.", o.Text)
}

// floorRepeatable replies may go to the same buyer more than once.
var floorRepeatable = map[string]bool{"floor_firm": true, "conditional_offer": true, "offer_unclear": true}

// applyFloor turns Glide's "decline_offer" into the best sale it can, when
// the listing has a floor below its asking price. Under the floor the bot
// repeats the floor (one counter, then "as low as I can go"). At or above it
// the bot takes the highest amount the buyer named, drops any condition like
// delivery, and asks when the amount is unclear. Only an accepted offer is
// handed to the seller, as a closed deal.
func (b *Bot) applyFloor(room string, event *TextEvent, choice *Choice, price *int, history []HistoryItem) *Choice {
	if choice == nil || choice.Key != "decline_offer" || b.Floors == nil || price == nil {
		return choice
	}
	floor, ok := b.Floors(listingTitle(b.Rooms.Name(room)))
	if !ok || floor <= 0 || floor >= *price {
		return choice
	}
	low := func() *Choice {
		counter := CounterOfferText(floor)
		countered := false
		for _, k := range b.State.RepliesSent[room] {
			countered = countered || k == "counter_offer"
		}
		for _, m := range history {
			countered = countered || (m.Role == "seller" && m.Text == counter)
		}
		if countered {
			return &Choice{Key: "floor_firm", Body: FloorFirmText(floor), FloorFrom: choice.Key}
		}
		return &Choice{Key: "counter_offer", Body: counter, FloorFrom: choice.Key}
	}
	amounts := OfferAmounts(event.Body)
	if len(amounts) == 0 {
		if strings.ContainsAny(event.Body, "0123456789") {
			// A number we could not read may be above the floor: ask rather than undercut it.
			return &Choice{Key: "offer_unclear", Body: UnclearOfferText, FloorFrom: choice.Key}
		}
		return low()
	}
	best := amounts[0]
	for _, a := range amounts[1:] {
		if a.Cents > best.Cents {
			best = a
		}
	}
	if best.Cents < floor*100 {
		return low()
	}
	if ConditionalOffer(event.Body) {
		return &Choice{Key: "conditional_offer", FloorFrom: choice.Key,
			Body: ConditionalOfferText(best, event.Body, b.Cfg.PickupLocation)}
	}
	return &Choice{Key: "accept_offer", Body: AcceptOfferText(best), FloorFrom: choice.Key,
		ThenHandover: b.Cfg.HandoverRoomID != "", Agreed: best.Text}
}
