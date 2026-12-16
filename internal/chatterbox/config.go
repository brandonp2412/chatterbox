package chatterbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
)

const (
	MarketplaceName               = "Marketplace"
	ListingMaxAgeSeconds          = 2700
	MaxMessageAgeMS               = 120_000
	RecoveryMaxAgeMS              = 24 * 60 * 60 * 1000
	RecoveryIntervalSeconds       = 60
	DefaultUnansweredAlertSeconds = 180
	UnansweredAlertText           = "Chatterbox didn't reply to this new chat. Over to you."
	DefaultGlideTimeoutSeconds    = 1800
	MaxGlideTimeoutSeconds        = 3600
	ReplyGraceSeconds             = 180
	ManualRequestMaxAgeSeconds    = 3600
	MaxSeen                       = 4096
	QuickResponsePrompt           = "Send a quick response"
	DefaultPickupAddressMessage   = "Great! The pickup address is {address}."
	BuyerReadyKey                 = "chatterbox_buyer_ready"
	BuyerReadyRule                = "chatterbox.buyer_ready"
)

var (
	BridgeFollowupPrompts = map[string]bool{QuickResponsePrompt: true, "Message sent": true}
	BridgeNotices         = map[string]bool{QuickResponsePrompt: true, "Message sent": true, "Your rating was submitted": true, "You can now rate each other": true}
	OptionalReplyKeys     = map[string]bool{"payment": true, "hold": true, "condition": true, "pickup_payment": true}
	DefaultPolicy         = []string{"The seller's price is firm."}
	ReplyKeys             = func() map[string]bool {
		keys := map[string]bool{}
		for _, k := range ReplyCandidates(intp(1), Available, &Config{PickupLocation: "x"}).Keys() {
			if k != "no_reply" {
				keys[k] = true
			}
		}
		for k := range OptionalReplyKeys {
			keys[k] = true
		}
		return keys
	}()
)

func intp(i int) *int { return &i }

// SortedReplyKeys lists the operator-selectable reply templates.
func SortedReplyKeys() []string {
	out := make([]string, 0, len(ReplyKeys))
	for k := range ReplyKeys {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Config is the validated config.json, with Python's defaults applied.
type Config struct {
	MarketplaceSpaceID     string
	SendEnabled            bool
	SelfSenders            []string
	GlideMinConfidence     float64
	GlideTimeoutSeconds    float64
	HandoverMinConfidence  float64
	HandoverRoomID         string
	CurrencySymbol         string
	PickupLocation         string
	PickupAddress          string
	PickupAddressMessage   string
	Replies                *OMap // reply key -> template, in file order
	Policy                 []string
	PolicySet              bool // false means "use DefaultPolicy"
	UnansweredAlertSeconds float64
	ReplyOnce              bool
	ReplyDelaySeconds      float64
	ReplyDelayJitter       float64 // up to this many random seconds on top
}

// ReplyAgeMS is how old a live event may be when its reply is finally sent.
func (c *Config) ReplyAgeMS() int64 {
	return MaxMessageAgeMS + int64((c.GlideTimeoutSeconds+ReplyGraceSeconds)*1000)
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		f, _ := x.Float64()
		return f != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// LoadConfig reads and validates config.json like the Python load_config.
func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseConfig(raw)
}

func ParseConfig(raw []byte) (*Config, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	var missing []string
	for _, k := range []string{"marketplace_space_id", "send_enabled", "self_senders"} {
		if _, ok := m[k]; !ok {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, fmt.Errorf("missing config keys: %v", missing)
	}
	c := &Config{}
	var err error
	space, ok := m["marketplace_space_id"].(string)
	if !ok || !strings.HasPrefix(space, "!") {
		return nil, errors.New("marketplace_space_id must be a Matrix room ID")
	}
	c.MarketplaceSpaceID = space
	if c.SendEnabled, ok = m["send_enabled"].(bool); !ok {
		return nil, errors.New("send_enabled must be boolean")
	}
	senders, ok := m["self_senders"].([]any)
	if !ok || len(senders) == 0 {
		return nil, errors.New("self_senders must contain the account's double puppet")
	}
	for _, s := range senders {
		str, ok := s.(string)
		if !ok {
			return nil, errors.New("self_senders must be Matrix user IDs")
		}
		c.SelfSenders = append(c.SelfSenders, str)
	}
	number := func(key string, def float64, valid func(float64) bool, msg string) (float64, error) {
		v, present := m[key]
		if !present {
			return def, nil
		}
		f, ok := pyNumber(v)
		if !ok || !valid(f) {
			return 0, errors.New(msg)
		}
		return f, nil
	}
	unit := func(f float64) bool { return f >= 0 && f <= 1 }
	if c.GlideMinConfidence, err = number("glide_min_confidence", 0.55, unit, "invalid Glide confidence threshold"); err != nil {
		return nil, err
	}
	if c.GlideTimeoutSeconds, err = number("glide_timeout_seconds", DefaultGlideTimeoutSeconds,
		func(f float64) bool { return f > 0 && f <= MaxGlideTimeoutSeconds }, "invalid Glide timeout"); err != nil {
		return nil, err
	}
	if c.HandoverMinConfidence, err = number("handover_min_confidence", 0.75, unit, "invalid handover confidence threshold"); err != nil {
		return nil, err
	}
	if v := m["handover_room_id"]; truthy(v) {
		s, ok := v.(string)
		if !ok || !strings.HasPrefix(s, "!") {
			return nil, errors.New("invalid handover room")
		}
		c.HandoverRoomID = s
	}
	str := func(key, def string) (string, error) {
		v, present := m[key]
		if !present {
			return def, nil
		}
		s, ok := v.(string)
		if !ok {
			return "", fmt.Errorf("%s must be a string", key)
		}
		return s, nil
	}
	if c.CurrencySymbol, err = str("currency_symbol", "$"); err != nil {
		return nil, err
	}
	if c.PickupLocation, err = str("pickup_location", ""); err != nil {
		return nil, err
	}
	if c.PickupAddress, err = str("pickup_address", ""); err != nil {
		return nil, err
	}
	if c.PickupAddressMessage, err = str("pickup_address_message", DefaultPickupAddressMessage); err != nil {
		return nil, err
	}
	if !strings.Contains(c.PickupAddressMessage, "{address}") {
		return nil, errors.New("pickup_address_message must contain {address}")
	}
	probe := *c
	probe.PickupAddress = "x"
	if _, err := PickupAddressMessage(&probe, intp(1)); err != nil {
		return nil, err
	}
	c.Replies = NewOMap()
	if rawReplies, present := m["replies"]; present {
		replies, err := orderedStrings(raw, "replies")
		if err != nil || rawReplies == nil {
			return nil, errors.New("replies must map reply keys to template strings")
		}
		var unknown []string
		for _, k := range replies.Keys() {
			if !ReplyKeys[k] {
				unknown = append(unknown, k)
			}
		}
		if len(unknown) > 0 {
			sort.Strings(unknown)
			return nil, fmt.Errorf("unknown reply keys: %v", unknown)
		}
		c.Replies = replies
	}
	if v, present := m["policy"]; present {
		list, ok := v.([]any)
		if !ok {
			return nil, errors.New("policy must be a list of sentences")
		}
		c.Policy = []string{}
		for _, item := range list {
			s, ok := item.(string)
			if !ok {
				return nil, errors.New("policy must be a list of sentences")
			}
			c.Policy = append(c.Policy, s)
		}
		c.PolicySet = true
	}
	if _, err := replyCandidates(intp(1), Available, c); err != nil {
		return nil, err
	}
	if c.UnansweredAlertSeconds, err = number("unanswered_alert_seconds", DefaultUnansweredAlertSeconds,
		func(f float64) bool { return f > 0 && f <= 86400 }, "invalid unanswered alert delay"); err != nil {
		return nil, err
	}
	c.ReplyOnce = true
	if v, present := m["reply_once"]; present {
		c.ReplyOnce = truthy(v)
	}
	c.ReplyDelaySeconds = 3
	if v, present := m["reply_delay_seconds"]; present {
		f, ok := pyNumber(v)
		if !ok {
			return nil, errors.New("reply_delay_seconds must be a number")
		}
		c.ReplyDelaySeconds = f
	}
	c.ReplyDelayJitter = 25
	if v, present := m["reply_delay_jitter_seconds"]; present {
		f, ok := pyNumber(v)
		if !ok || f < 0 || f > 600 {
			return nil, errors.New("reply_delay_jitter_seconds must be a number from 0 to 600")
		}
		c.ReplyDelayJitter = f
	}
	return c, nil
}

// orderedStrings decodes object key `field` of the top-level JSON object as
// an ordered string map. Python keeps the file's key order; so must we.
func orderedStrings(raw []byte, field string) (*OMap, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(top[field]))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, errors.New("not an object")
	}
	out := NewOMap()
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		var value any
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		s, ok := value.(string)
		if !ok {
			return nil, errors.New("template is not a string")
		}
		out.Set(keyTok.(string), s)
	}
	return out, nil
}

func (c *Config) policy() []string {
	if c.PolicySet {
		return c.Policy
	}
	return DefaultPolicy
}

// Availability is the listing snapshot's tri-state flag (Python True/False/None).
type Availability int

const (
	Unknown Availability = iota
	Available
	Unavailable
)

// ReplyCandidates returns the reply templates on offer, in Python's order.
func ReplyCandidates(price *int, available Availability, cfg *Config) *OMap {
	out, err := replyCandidates(price, available, cfg)
	if err != nil {
		panic(err) // templates were validated at load time
	}
	return out
}

func replyCandidates(price *int, available Availability, cfg *Config) (*OMap, error) {
	options := NewOMap().Set("no_reply", "")
	if available != Available {
		return options, nil
	}
	if cfg == nil {
		cfg = &Config{}
	}
	pickup := cfg.PickupLocation
	listed := listedText(price)
	options.Set("greeting", "Hi! Are you interested in the item?")
	options.Set("decline_offer", fmt.Sprintf("Thanks for the offer! I'm sticking with %s for now.", listed))
	if price != nil {
		options.Set("price_question", fmt.Sprintf("It's $%d, as listed.", *price))
	} else {
		options.Set("price_question", "I'm asking the price shown in the listing.")
	}
	options.Set("acknowledge", "No worries!")
	options.Set("availability", "Yes, it's available! Are you interested?")
	if pickup != "" {
		options.Set("pickup", fmt.Sprintf("Pickup is in %s.", pickup))
		options.Set("delivery", fmt.Sprintf("Sorry, pickup only, in %s.", pickup))
		options.Set("availability_pickup", fmt.Sprintf("Yes, it's available! Pickup is in %s.", pickup))
	}
	if cfg.Replies != nil {
		for _, key := range cfg.Replies.Keys() {
			_, present := options.Get(key)
			if OptionalReplyKeys[key] || (present && key != "no_reply") {
				template, _ := cfg.Replies.Get(key)
				text, err := pyFormat(template.(string), map[string]string{
					"price": priceText(price), "listed": listed, "pickup": pickup,
				})
				if err != nil {
					return nil, err
				}
				options.Set(key, text)
			}
		}
	}
	return options, nil
}

// CandidateText returns a candidate's text and whether the key is offered.
func CandidateText(c *OMap, key string) (string, bool) {
	v, ok := c.Get(key)
	if !ok {
		return "", false
	}
	return v.(string), true
}

// PickupAddressMessage is the closing message that gives a ready buyer the
// exact address, or "" when none is configured.
func PickupAddressMessage(cfg *Config, price *int) (string, error) {
	address := pyStrip(cfg.PickupAddress)
	if address == "" {
		return "", nil
	}
	template := cfg.PickupAddressMessage
	if template == "" {
		template = DefaultPickupAddressMessage
	}
	return pyFormat(template, map[string]string{
		"address": address, "price": priceText(price), "listed": listedText(price), "pickup": cfg.PickupLocation,
	})
}

// MustPickupAddressMessage is PickupAddressMessage for validated config.
func MustPickupAddressMessage(cfg *Config, price *int) string {
	s, err := PickupAddressMessage(cfg, price)
	if err != nil {
		return ""
	}
	return s
}
