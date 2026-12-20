package chatterbox

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"time"
)

// Timeline is how the bot reads Matrix. All calls are reads.
type Timeline interface {
	// Raw returns message envelopes (any type), newest first, and a cursor.
	Raw(room string, limit int, from string) ([]RawEvent, string, error)
	// Texts returns decrypted m.text messages, newest first, from the newest
	// `limit` events (only message and encrypted events when filtered).
	Texts(room string, limit int, filtered bool) ([]*TextEvent, error)
	State(room string) ([]StateEvent, error)
}

// Actor performs everything that reaches another person or changes Matrix.
type Actor interface {
	// SendText sends one encrypted m.text and returns its event ID.
	SendText(room, body, txn string) (string, error)
	SellerPing(room, owner, buyerEvent, txn, body string) (string, error)
	HandoverNotification(handoverRoom, owner, txn, body string) (string, error)
}

// Rooms is the verified Marketplace room registry shared by all events.
type Rooms struct {
	mu        sync.Mutex
	allowed   map[string]bool
	names     map[string]string
	encrypted map[string]bool
}

func NewRooms() *Rooms {
	return &Rooms{allowed: map[string]bool{}, names: map[string]string{}, encrypted: map[string]bool{}}
}

func (r *Rooms) Allowed(room string) bool { r.mu.Lock(); defer r.mu.Unlock(); return r.allowed[room] }
func (r *Rooms) Encrypted(room string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.encrypted[room]
}
func (r *Rooms) Name(room string) string { r.mu.Lock(); defer r.mu.Unlock(); return r.names[room] }

func (r *Rooms) List() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.allowed))
	for k := range r.allowed {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func isEncrypted(state []StateEvent) bool {
	for _, e := range state {
		if e.Type == "m.room.encryption" {
			return true
		}
	}
	return false
}

func spaceChildren(state []StateEvent, requireList bool) (map[string]bool, bool) {
	named := false
	children := map[string]bool{}
	for _, e := range state {
		if e.Type == "m.room.name" && e.Content["name"] == MarketplaceName {
			named = true
		}
		if e.Type == "m.space.child" && e.StateKey != nil {
			via := e.Content["via"]
			if requireList {
				if list, ok := via.([]any); ok && len(list) > 0 {
					children[*e.StateKey] = true
				}
			} else if truthy(via) {
				children[*e.StateKey] = true
			}
		}
	}
	return children, named
}

// Refresh mirrors Bot.refresh_rooms.
func (r *Rooms) Refresh(tl Timeline, space string, log *slog.Logger) error {
	state, err := tl.State(space)
	if err != nil {
		return err
	}
	children, named := spaceChildren(state, true)
	if !named {
		return errors.New("configured space is not named Marketplace: refusing all sends")
	}
	verified := map[string]bool{}
	names := map[string]string{}
	encrypted := map[string]bool{}
	keys := make([]string, 0, len(children))
	for k := range children {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, room := range keys {
		roomState, err := tl.State(room)
		if err != nil {
			log.Warn("Room verification failed; leaving it ineligible", "error_type", fmt.Sprintf("%T", err))
			continue
		}
		if ClassifyMarketplaceRoom(space, roomState, children, room) {
			verified[room] = true
			names[room] = BridgeListingName(roomState)
			encrypted[room] = isEncrypted(roomState)
		}
	}
	r.mu.Lock()
	r.allowed, r.names, r.encrypted = verified, names, encrypted
	r.mu.Unlock()
	log.Info(fmt.Sprintf("Verified %d Marketplace rooms (%d excluded)", len(verified), len(children)-len(verified)))
	return nil
}

// Verify mirrors LiveReplies.verify for one room.
func (r *Rooms) Verify(tl Timeline, space, room string) (bool, error) {
	state, err := tl.State(space)
	if err != nil {
		return false, err
	}
	children, named := spaceChildren(state, false)
	if !named || !children[room] {
		return false, nil
	}
	roomState, err := tl.State(room)
	if err != nil {
		return false, err
	}
	valid := ClassifyMarketplaceRoom(space, roomState, children, room)
	r.mu.Lock()
	defer r.mu.Unlock()
	if valid {
		r.names[room] = BridgeListingName(roomState)
		r.allowed[room] = true
		r.encrypted[room] = isEncrypted(roomState)
	} else {
		delete(r.names, room)
		delete(r.allowed, room)
	}
	return valid, nil
}

// Outcome is what handling one event led to, for logs and comparison.
type Outcome struct {
	Action  string `json:"action"` // none, reply, handover, manual_room
	Key     string `json:"key,omitempty"`
	Body    string `json:"body,omitempty"`
	Reason  string `json:"reason,omitempty"`
	EventID string `json:"sent_event_id,omitempty"`
	// FloorFrom is what Glide picked before a floor price changed the decision.
	FloorFrom string `json:"floor_from,omitempty"`
	// PickupAddress is what a dry run would send after a handover.
	PickupAddress string `json:"pickup_address,omitempty"`
}

// HandleOpts are handle_event's keyword arguments. Replay is an operator's
// explicit request for one event (manual reply or one-shot): it skips the
// freshness and seller-handled gates. DryRun decides without sending or
// recording anything.
type HandleOpts struct {
	Recovery     bool
	Replay       bool
	DryRun       bool
	ManualChoice string
}

func none(reason string) *Outcome { return &Outcome{Action: "none", Reason: reason} }

// Bot holds the decision logic of the Python Bot class.
type Bot struct {
	Cfg          *Config
	UserID       string
	SelfSenders  map[string]bool
	State        *State
	Persist      func() error
	TL           Timeline
	Actor        Actor
	Decider      Decider
	Rooms        *Rooms
	ListingsPath string
	Log          *slog.Logger
	StartedMS    int64

	// Now is the decision clock; real time in live mode.
	Now func() time.Time
	// ListingNow is the clock for listing freshness.
	ListingNow func() time.Time
	Sleep      func(time.Duration)
	// VerifyLiveRoom re-checks space membership before a send; nil means refresh all rooms.
	VerifyLiveRoom func(room string) bool
	// Floors returns the seller's secret lowest price for a listing title.
	Floors func(title string) (int, bool)

	seen map[string]bool
}

func (b *Bot) Init() {
	if b.State == nil {
		b.State = NewState()
	}
	b.seen = map[string]bool{}
	for _, id := range b.State.Seen {
		b.seen[id] = true
	}
	if b.Now == nil {
		b.Now = time.Now
	}
	if b.ListingNow == nil {
		b.ListingNow = time.Now
	}
	if b.Sleep == nil {
		b.Sleep = time.Sleep
	}
	if b.Persist == nil {
		b.Persist = func() error { return nil }
	}
	if b.Log == nil {
		b.Log = slog.Default()
	}
}

// BurstWindowMS is how far back unanswered buyer messages count as part of
// the newest one.
const BurstWindowMS = 10 * 60 * 1000

func (b *Bot) nowMS() int64 { return b.Now().UnixMilli() }

func (b *Bot) persist() {
	if len(b.State.Seen) > MaxSeen {
		b.State.Seen = b.State.Seen[len(b.State.Seen)-MaxSeen:]
	}
	if err := b.Persist(); err != nil {
		b.Log.Error("State write failed", "error", err)
	}
}

func (b *Bot) isEcho(id string) bool {
	_, ok := b.State.BotEchoes[id]
	return ok
}

// ListingForRoom mirrors listing_for_room.
func (b *Bot) ListingForRoom(room string) (*int, Availability) {
	return ListingInfo(b.Rooms.Name(room), b.ListingsPath, b.ListingNow())
}

func (b *Bot) active(room string) bool { _, a := b.ListingForRoom(room); return a == Available }

func AttemptID(room, eventID string) string {
	sum := sha256.Sum256([]byte(room + "\x00" + eventID))
	return hex.EncodeToString(sum[:])[:32]
}

func HandoverTxn(room string) string {
	sum := sha256.Sum256([]byte(room))
	return "chatterbox-" + hex.EncodeToString(sum[:])
}

func AddressTxn(room string) string {
	sum := sha256.Sum256([]byte(room))
	return "chatterbox-address-" + hex.EncodeToString(sum[:])[:32]
}

func UnansweredTxn(room, eventID string) string {
	return "chatterbox-unanswered-" + AttemptID(room, eventID)
}

// RecentInbound mirrors recent_inbound.
func RecentInbound(event *TextEvent, startedMS, nowMS, maxAgeMS int64) bool {
	stamp := event.OriginServerTS
	return startedMS <= stamp && stamp <= nowMS+15_000 && nowMS-stamp <= maxAgeMS
}

// Seen mirrors Bot.seen: true if already seen, else records it.
func (b *Bot) Seen(eventID string) bool {
	if b.seen[eventID] {
		return true
	}
	b.seen[eventID] = true
	b.State.Seen = append(b.State.Seen, eventID)
	if len(b.State.Seen) > MaxSeen {
		evicted := b.State.Seen[:len(b.State.Seen)-MaxSeen]
		b.State.Seen = b.State.Seen[len(b.State.Seen)-MaxSeen:]
		for _, id := range evicted {
			delete(b.seen, id)
		}
	}
	return false
}

func (b *Bot) HasSeen(eventID string) bool { return b.seen[eventID] }

// DetectManualHistory mirrors detect_manual_history for the given rooms.
func (b *Bot) DetectManualHistory(rooms []string) bool {
	complete := true
	for _, room := range rooms {
		if b.State.IsManual(room) {
			continue
		}
		cursor := ""
		manual := false
		overflow := true
		var err error
		for i := 0; i < 10; i++ {
			var events []RawEvent
			events, cursor, err = b.TL.Raw(room, 100, cursor)
			if err != nil {
				break
			}
			for _, e := range events {
				if isMessageType(e.Type) && b.SelfSenders[e.Sender] && !b.isEcho(e.EventID) {
					manual = true
					break
				}
			}
			if manual || len(events) < 100 || cursor == "" {
				overflow = false
				break
			}
		}
		if err != nil {
			complete = false
			b.Log.Warn("Could not audit room history; will retry", "error_type", fmt.Sprintf("%T", err))
			continue
		}
		if manual || overflow {
			b.State.AddManual(room)
		}
	}
	b.persist()
	b.Log.Info(fmt.Sprintf("Conversations with previous user participation: %d", len(b.State.ManualRooms)))
	return complete
}

// IsLatestInbound mirrors is_latest_inbound.
func (b *Bot) IsLatestInbound(room, eventID string) (bool, error) {
	batch, _, err := b.TL.Raw(room, 25, "")
	if err != nil {
		return false, err
	}
	var messages []RawEvent
	for _, x := range batch {
		if isMessageType(x.Type) {
			messages = append(messages, x)
		}
	}
	if len(messages) == 0 || b.SelfSenders[messages[0].Sender] {
		return false, nil
	}
	if messages[0].EventID == eventID {
		return true, nil
	}
	index := -1
	for i, m := range messages {
		if i >= 4 {
			break
		}
		if m.EventID == eventID {
			index = i
			break
		}
	}
	if index < 0 {
		return false, nil
	}
	target, newer := messages[index], messages[:index]
	for _, m := range newer {
		delta := m.OriginServerTS - target.OriginServerTS
		if m.Sender != target.Sender || delta < 0 || delta > 15000 {
			return false, nil
		}
	}
	texts, err := b.TL.Texts(room, 25, false)
	if err != nil {
		return false, nil
	}
	byID := map[string]*TextEvent{}
	for _, t := range texts {
		byID[t.EventID] = t
	}
	original := byID[eventID]
	if original == nil || BridgeNotices[pyStrip(original.Body)] {
		return false, nil
	}
	for _, m := range newer {
		notice := byID[m.EventID]
		if notice == nil || !BridgeFollowupPrompts[pyStrip(notice.Body)] {
			return false, nil
		}
	}
	return true, nil
}

// Choice is an adjudicated reply, or a handover when Key is "handover".
type Choice struct {
	Key, Body string
	// FloorFrom is Glide's own pick when a floor price changed it.
	FloorFrom string
	// ThenHandover hands the chat over after the reply is sent; Agreed is the accepted amount.
	ThenHandover bool
	Agreed       string
	// Neg is the negotiation state to save once this reply is sent.
	Neg *Negotiation
}

// Adjudicate mirrors Bot.adjudicate (Glide inference, no manual choice).
func (b *Bot) Adjudicate(room string, event *TextEvent, manualChoice string) (*Choice, error) {
	price, available := b.ListingForRoom(room)
	if available != Available {
		return nil, nil
	}
	items, err := b.TL.Texts(room, 30, true)
	if err != nil {
		return nil, nil
	}
	type timed struct {
		HistoryItem
		ts int64
	}
	var all []timed
	for i := len(items) - 1; i >= 0; i-- {
		item := items[i]
		if item.EventID == event.EventID {
			continue
		}
		if item.OriginServerTS > event.OriginServerTS || BridgeNotices[pyStrip(item.Body)] {
			continue
		}
		if !b.SelfSenders[item.Sender] && item.Sender != event.Sender {
			continue
		}
		role := "buyer"
		if b.SelfSenders[item.Sender] {
			role = "seller"
		}
		all = append(all, timed{HistoryItem{Role: role, Text: pyPrefix(item.Body, 600)}, item.OriginServerTS})
	}
	// A buyer often splits one question over several quick messages ("What's
	// your last price?" then "?"). Only the newest is handled, so read the
	// unanswered ones just before it as part of it.
	burst := len(all)
	for burst > 0 && all[burst-1].Role == "buyer" && event.OriginServerTS-all[burst-1].ts <= BurstWindowMS {
		burst--
	}
	latest := event.Body
	if burst < len(all) {
		parts := make([]string, 0, len(all)-burst+1)
		for _, t := range all[burst:] {
			parts = append(parts, t.Text)
		}
		latest = strings.Join(append(parts, event.Body), "\n")
	}
	history := make([]HistoryItem, 0, burst)
	for _, t := range all[:burst] {
		history = append(history, t.HistoryItem)
	}
	roomName := b.Rooms.Name(room)
	if p2, a2 := b.ListingForRoom(room); a2 != available || !sameInt(p2, price) {
		return nil, nil
	}
	candidates := ReplyCandidates(price, available, b.Cfg)
	if len(history) > 12 {
		history = history[len(history)-12:]
	}
	payload := GlideRequest(pyPrefix(roomName, 300), history, pyPrefix(latest, 1200), candidates,
		available, price, b.Cfg.PickupLocation, b.Cfg.policy())
	var choice *Choice
	if manualChoice != "" {
		if manualChoice == "handover" && b.Cfg.HandoverRoomID != "" {
			choice = &Choice{Key: "handover"}
		} else if text, ok := CandidateText(candidates, manualChoice); ok && text != "" {
			choice = &Choice{Key: manualChoice, Body: text}
		}
	} else {
		timeout := time.Duration(b.Cfg.GlideTimeoutSeconds * float64(time.Second))
		result, err := b.Decider.Decide(payload, timeout)
		if err != nil {
			b.Log.Error("Glide adjudication failed closed", "error", err.Error())
			return nil, err
		}
		if b.Cfg.HandoverRoomID != "" && SelectedHandover(result, b.Cfg.HandoverMinConfidence) {
			choice = &Choice{Key: "handover"}
		} else if key, body, ok := SelectedReply(result, candidates, b.Cfg.GlideMinConfidence); ok {
			choice = &Choice{Key: key, Body: body}
		}
		b.Log.Info("Glide answered", "room", room, "event", event.EventID,
			"reply", result["reply"].Choice, "reply_confidence", result["reply"].Confidence,
			"handover", result["handover"].Choice, "handover_confidence", result["handover"].Confidence)
	}
	if choice != nil && choice.Key == "handover" && manualChoice != "" {
		return choice, nil
	}
	p3, a3 := b.ListingForRoom(room)
	if choice != nil && choice.Key != "handover" {
		if text, ok := CandidateText(ReplyCandidates(p3, a3, b.Cfg), choice.Key); !ok || text != choice.Body {
			b.Log.Info("Listing changed during Glide adjudication; suppressing reply")
			return nil, nil
		}
	}
	if manualChoice == "" && a3 == Available {
		// An operator's explicit pick is sent as chosen.
		choice = b.applyFloor(room, latest, choice, p3)
	}
	if choice == nil {
		b.Log.Info("Glide adjudicated no reply or insufficient confidence")
		return nil, nil
	}
	if choice.Key == "handover" {
		return choice, nil
	}
	if b.Cfg.ReplyOnce && !floorRepeatable[choice.Key] {
		for _, k := range b.State.RepliesSent[room] {
			if k == choice.Key {
				return nil, nil
			}
		}
		for _, m := range history {
			if m.Role == "seller" && m.Text == choice.Body {
				return nil, nil
			}
		}
	}
	return choice, nil
}

func sameInt(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// AddressResult is the tri-state result of SendPickupAddress.
type AddressResult int

const (
	AddressNotApplicable AddressResult = iota
	AddressSent
	AddressNotSent
)

// SendPickupAddress mirrors send_pickup_address.
func (b *Bot) SendPickupAddress(room string) AddressResult {
	record := b.State.Handovers[room]
	switch record.Address {
	case "pending":
	case "sent":
		return AddressSent
	case "started", "failed":
		return AddressNotSent
	default:
		return AddressNotApplicable
	}
	body := MustPickupAddressMessage(b.Cfg, record.Price)
	if body == "" || !b.Cfg.SendEnabled || b.State.IsManual(room) || !b.Rooms.Allowed(room) ||
		!b.Rooms.Encrypted(room) || !b.active(room) {
		record.Address = "skipped"
		b.persist()
		return AddressNotApplicable
	}
	record.Address = "started"
	b.persist()
	eventID, err := b.sendText(room, body, AddressTxn(room))
	if err != nil {
		record.Address = "failed"
		b.persist()
		b.Log.Error("Pickup address send failed; the seller will be told", "error_type", fmt.Sprintf("%T", err))
		return AddressNotSent
	}
	if eventID == "" {
		record.Address = "skipped"
		b.persist()
		return AddressNotApplicable
	}
	record.Address = "sent"
	b.State.BotEchoes[eventID] = b.nowMS()
	b.State.RepliesSent[room] = append(b.State.RepliesSent[room], "pickup_address")
	b.persist()
	b.Log.Info("Sent the pickup address to a ready buyer")
	return AddressSent
}

func addressNote(r AddressResult) (string, bool) {
	switch r {
	case AddressSent:
		return "Pickup address sent.", true
	case AddressNotSent:
		return "The pickup address was NOT sent.", true
	}
	return "", false
}

// BuyerReadyBody mirrors send_buyer_ready_ping's body.
func BuyerReadyBody(price *int, currency string, address AddressResult) string {
	amount := ""
	if price != nil {
		amount = fmt.Sprintf(" (listed at %s%d)", currency, *price)
	}
	note := ""
	if n, ok := addressNote(address); ok {
		note = " " + n
	}
	return fmt.Sprintf("Buyer is ready%s.%s Over to you.", amount, note)
}

// AgreedReadyBody pings the seller after the bot accepted an offer.
func AgreedReadyBody(agreed string, price *int, currency string, address AddressResult) string {
	listed := ""
	if price != nil {
		listed = fmt.Sprintf(", listed at %s%d", currency, *price)
	}
	note := ""
	if n, ok := addressNote(address); ok {
		note = " " + n
	}
	return fmt.Sprintf("Buyer agreed to %s%s.%s Over to you.", agreed, listed, note)
}

// DeliverHandover mirrors deliver_handover.
func (b *Bot) DeliverHandover(room string) (string, error) {
	record := b.State.Handovers[room]
	if record.NotificationEventID != "" {
		return record.NotificationEventID, nil
	}
	addressSent := b.SendPickupAddress(room)
	alertID := ""
	if record.EventID != "" {
		body := BuyerReadyBody(record.Price, b.Cfg.CurrencySymbol, addressSent)
		if record.Agreed != "" {
			body = AgreedReadyBody(record.Agreed, record.Price, b.Cfg.CurrencySymbol, addressSent)
		}
		id, err := b.Actor.SellerPing(room, b.UserID, record.EventID, record.Txn, body)
		if err != nil {
			b.Log.Warn("In-chat buyer ping failed; using the handover room", "error_type", fmt.Sprintf("%T", err))
		} else {
			alertID = id
		}
	}
	if alertID == "" {
		body := record.Body
		if n, ok := addressNote(addressSent); ok {
			body += "\n" + n
		}
		id, err := b.Actor.HandoverNotification(b.Cfg.HandoverRoomID, b.UserID, record.Txn, body)
		if err != nil {
			return "", err
		}
		alertID = id
	}
	record.NotificationEventID = alertID
	b.persist()
	b.Log.Info("Marketplace handover notification delivered")
	return alertID, nil
}

// AlertIfUnanswered mirrors alert_if_unanswered.
func (b *Bot) AlertIfUnanswered(room string, busy map[string]bool) (bool, error) {
	if _, ok := b.State.UnansweredAlerts[room]; ok {
		return false, nil
	}
	if b.State.IsManual(room) || len(b.State.RepliesSent[room]) > 0 {
		return false, nil
	}
	if _, ok := b.State.Handovers[room]; ok {
		return false, nil
	}
	batch, _, err := b.TL.Raw(room, 50, "")
	if err != nil {
		return false, err
	}
	var messages []RawEvent
	for _, e := range batch {
		if isMessageType(e.Type) {
			messages = append(messages, e)
		}
	}
	for _, e := range messages {
		if b.SelfSenders[e.Sender] {
			return false, nil
		}
	}
	var buyer *RawEvent
	for i := range messages {
		if strings.HasPrefix(messages[i].Sender, "@facebook_") {
			buyer = &messages[i]
			break
		}
	}
	if buyer == nil || buyer.EventID == "" || busy[buyer.EventID] {
		return false, nil
	}
	stamp := buyer.OriginServerTS
	delayMS := int64(b.Cfg.UnansweredAlertSeconds * 1000)
	if stamp < b.State.UnansweredAlertSince {
		return false, nil
	}
	if b.nowMS()-stamp < delayMS {
		return false, nil
	}
	eventID := buyer.EventID
	txn := UnansweredTxn(room, eventID)
	alertID, err := b.Actor.SellerPing(room, b.UserID, eventID, txn, UnansweredAlertText)
	if err != nil {
		if b.Cfg.HandoverRoomID == "" {
			return false, err
		}
		b.Log.Warn("In-chat unanswered alert failed; using the handover room", "error_type", fmt.Sprintf("%T", err))
		alertID, err = b.Actor.HandoverNotification(b.Cfg.HandoverRoomID, b.UserID, txn,
			fmt.Sprintf("Marketplace · No reply sent\n%s\nhttps://matrix.to/#/%s/%s", b.Rooms.Name(room), room, eventID))
		if err != nil {
			return false, err
		}
	}
	b.State.UnansweredAlerts[room] = &Alert{EventID: eventID, NotificationEventID: alertID}
	b.persist()
	b.Log.Info("Unanswered new Marketplace chat alert delivered")
	return true, nil
}

// sendText mirrors Bot.send_text: "" with nil error means the listing went inactive.
func (b *Bot) sendText(room, body, txn string) (string, error) {
	if !b.active(room) {
		return "", nil
	}
	return b.Actor.SendText(room, body, txn)
}

// QueueHandover mirrors queue_handover.
func (b *Bot) QueueHandover(room string, event *TextEvent) error {
	return b.queueHandover(room, event, "")
}

func (b *Bot) queueHandover(room string, event *TextEvent, agreed string) error {
	if _, ok := b.State.Handovers[room]; !ok {
		price, available := b.ListingForRoom(room)
		if available != Available {
			return nil
		}
		if latest, err := b.IsLatestInbound(room, event.EventID); err != nil || !latest {
			return err
		}
		if b.VerifyLiveRoom != nil && !b.VerifyLiveRoom(room) {
			return nil
		}
		b.State.Handovers[room] = &Handover{
			Txn: HandoverTxn(room), EventID: event.EventID, Price: price, Address: "pending",
			Body:   HandoverMessage(room, event.EventID, b.Rooms.Name(room), price, event.Body, b.Cfg.CurrencySymbol),
			Agreed: agreed,
		}
		if agreed != "" {
			b.State.Handovers[room].Body += "\nAgreed: " + agreed
		}
		b.persist()
	}
	_, err := b.DeliverHandover(room)
	return err
}

// HandleEvent mirrors Bot.handle_event for live and recovery events.
func (b *Bot) HandleEvent(room string, event *TextEvent, recovery bool) (*Outcome, error) {
	return b.Handle(room, event, HandleOpts{Recovery: recovery})
}

// Handle is handle_event with all of its options.
func (b *Bot) Handle(room string, event *TextEvent, o HandleOpts) (*Outcome, error) {
	if b.seen[event.EventID] && !o.Replay && !o.DryRun {
		return none("already seen"), nil
	}
	outcome, err := b.handleEvent(room, event, o)
	if err != nil {
		// A failed decision is not completed; recovery may try again.
		return outcome, err
	}
	if !o.DryRun && b.active(room) {
		b.Seen(event.EventID)
		b.persist()
	}
	return outcome, err
}

func (b *Bot) handleEvent(room string, event *TextEvent, o HandleOpts) (*Outcome, error) {
	recovery := o.Recovery
	if !b.Rooms.Allowed(room) || !b.Rooms.Encrypted(room) {
		return none("room not verified or not encrypted"), nil
	}
	if !b.active(room) {
		return none("listing inactive or unverified"), nil
	}
	eventID := event.EventID
	if b.SelfSenders[event.Sender] {
		if o.DryRun {
			return none("own message"), nil
		}
		if !b.isEcho(eventID) {
			b.State.AddManual(room)
			b.persist()
			return &Outcome{Action: "manual_room", Reason: "seller replied by hand"}, nil
		}
		return none("own echo"), nil
	}
	nowMS := b.nowMS()
	started := b.StartedMS
	maxAge := b.Cfg.ReplyAgeMS()
	if recovery {
		started = 0
		maxAge = RecoveryMaxAgeMS + b.Cfg.ReplyAgeMS()
	}
	if !o.Replay && !RecentInbound(event, started, nowMS, maxAge) {
		b.Log.Info("Skipped stale Marketplace event")
		return none("stale"), nil
	}
	if _, ok := b.State.Handovers[room]; ok && !o.DryRun {
		return none("already handed over"), nil
	}
	manualRoom := b.State.IsManual(room)
	if !o.Replay && manualRoom && b.Cfg.HandoverRoomID == "" {
		b.Log.Info("Skipped previously handled Marketplace conversation")
		return none("seller already handles this chat"), nil
	}
	if !strings.HasPrefix(event.Sender, "@facebook_") {
		return none("not a bridged buyer"), nil
	}
	if event.RelatesTo {
		return none("reply, edit or reaction"), nil
	}
	if stripped := pyStrip(event.Body); stripped == "" || BridgeNotices[stripped] {
		return none("empty or bridge notice"), nil
	}
	b.Sleep(b.replyDelay())
	if !b.active(room) {
		return none("listing inactive"), nil
	}
	if latest, err := b.IsLatestInbound(room, eventID); err != nil || !latest {
		return none("not the latest message"), err
	}
	manualChoice := ""
	if o.DryRun || o.Replay {
		manualChoice = o.ManualChoice
	}
	choice, err := b.Adjudicate(room, event, manualChoice)
	if err != nil {
		return none("Glide failed"), err
	}
	if choice == nil {
		return none("Glide chose no reply, low confidence, or reply already given"), nil
	}
	if choice.Key == "handover" {
		if o.DryRun {
			preview := &Outcome{Action: "would_notify"}
			price, _ := b.ListingForRoom(room)
			if address, err := PickupAddressMessage(b.Cfg, price); err == nil && address != "" && !b.State.IsManual(room) {
				preview.PickupAddress = address
			}
			return preview, nil
		}
		if b.Cfg.SendEnabled && b.Cfg.HandoverRoomID != "" {
			before := b.State.Handovers[room]
			if err := b.QueueHandover(room, event); err != nil {
				return &Outcome{Action: "handover", Reason: "handover delivery failed"}, err
			}
			if before == nil && b.State.Handovers[room] == nil {
				return none("handover dropped: no longer latest or listing inactive"), nil
			}
			return &Outcome{Action: "handover", FloorFrom: choice.FloorFrom}, nil
		}
		return none("handover chosen but sending disabled"), nil
	}
	if manualRoom && !o.Replay {
		return none("seller already handles this chat"), nil
	}
	if o.DryRun {
		if !b.active(room) {
			return none("listing inactive"), nil
		}
		return &Outcome{Action: "would_reply", Key: choice.Key, Body: choice.Body, FloorFrom: choice.FloorFrom}, nil
	}
	if !b.Cfg.SendEnabled {
		b.Log.Info("Dry run: Glide selected a reply (no send)")
		return none("sending disabled"), nil
	}
	if b.VerifyLiveRoom != nil {
		if !b.VerifyLiveRoom(room) {
			b.Log.Info("Skipped Marketplace event: membership changed")
			return none("membership changed"), nil
		}
	} else if err := b.Rooms.Refresh(b.TL, b.Cfg.MarketplaceSpaceID, b.Log); err != nil {
		return none("room refresh failed"), err
	}
	if !b.Rooms.Allowed(room) || (!o.Replay && b.State.IsManual(room)) || !b.Rooms.Encrypted(room) {
		return none("room no longer eligible"), nil
	}
	if !o.Replay && !RecentInbound(event, started, b.nowMS(), maxAge) {
		b.Log.Info("Skipped Marketplace event: expired before send")
		return none("expired before send"), nil
	}
	if latest, err := b.IsLatestInbound(room, eventID); err != nil || !latest {
		b.Log.Info("Skipped Marketplace event: no longer latest")
		return none("no longer latest"), err
	}
	if !b.active(room) {
		return none("listing inactive"), nil
	}
	attemptID := AttemptID(room, eventID)
	if _, ok := b.State.Attempts[attemptID]; ok {
		return none("already attempted"), nil
	}
	b.State.Attempts[attemptID] = "started"
	b.persist()
	sent, err := b.sendText(room, choice.Body, attemptID)
	if err != nil {
		b.Log.Error("Encrypted Matrix send failed; intent retained to prevent replay", "error_type", fmt.Sprintf("%T", err))
		return &Outcome{Action: "reply", Key: choice.Key, Body: choice.Body, Reason: "send failed"}, nil
	}
	if sent == "" {
		return none("listing went inactive before send"), nil
	}
	b.State.Attempts[attemptID] = "sent"
	b.State.BotEchoes[sent] = nowMS
	b.State.LastReplyMS[room] = b.nowMS()
	b.State.RepliesSent[room] = append(b.State.RepliesSent[room], choice.Key)
	if choice.Neg != nil {
		b.State.Negotiations[room] = choice.Neg
	}
	b.persist()
	if manualChoice != "" {
		b.Log.Info("Sent one encrypted Marketplace reply (operator selected)")
	} else {
		b.Log.Info("Sent one encrypted Marketplace reply (Glide adjudicated)")
	}
	out := &Outcome{Action: "reply", Key: choice.Key, Body: choice.Body, EventID: sent, FloorFrom: choice.FloorFrom}
	if choice.ThenHandover {
		if err := b.queueHandover(room, event, choice.Agreed); err != nil {
			out.Reason = "offer accepted; handover delivery failed"
			return out, err
		}
	}
	return out, nil
}

// replyDelay is a random pause, so replies do not arrive with machine timing.
func (b *Bot) replyDelay() time.Duration {
	seconds := b.Cfg.ReplyDelaySeconds + rand.Float64()*b.Cfg.ReplyDelayJitter
	return time.Duration(seconds * float64(time.Second))
}
