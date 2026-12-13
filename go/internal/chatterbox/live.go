package chatterbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
)

// Live is the reply service on the bot's own encrypted Matrix device, the Go
// port of LiveReplies. It sends replies, seller pings and handovers itself.
type Live struct {
	Cfg    *Config
	UserID string
	// API is a read-only client on the bot's account, for every read.
	API *MatrixAPI
	// Seller is the bot's account with writes allowed, used only to invite
	// the notification account and set push rules, as Python did.
	Seller *MatrixAPI
	// Notify is the notification account; nil when it is not configured.
	Notify       *MatrixAPI
	Crypto       *LiveCrypto
	Backup       *BackupDecryptor
	Decider      Decider
	ListingsPath string
	StatePath    string
	Floors       *FloorStore
	Log          *slog.Logger
	// Actor replaces the real sender in tests; nil sends for real.
	Actor Actor

	ctx         context.Context
	bot         *Bot
	big         sync.Mutex // guards bot and its state, like Python's event loop
	rooms       *Rooms
	tl          *LiveTimeline
	startedMS   int64
	selfSenders map[string]bool
	verifyMu    sync.Mutex

	mu        sync.Mutex
	tasks     map[string]bool
	locks     map[string]*sync.Mutex
	audited   map[string]bool
	requested map[string]bool
}

// unlockingDecider releases the bot lock while Glide thinks, so other chats
// carry on, as awaiting inference did in Python.
type unlockingDecider struct {
	inner Decider
	mu    *sync.Mutex
}

func (d unlockingDecider) Decide(payload *OMap, timeout time.Duration) (GlideResult, error) {
	d.mu.Unlock()
	defer d.mu.Lock()
	return d.inner.Decide(payload, timeout)
}

func (l *Live) withBot(f func(b *Bot)) {
	l.big.Lock()
	defer l.big.Unlock()
	f(l.bot)
}

func (l *Live) active(room string) bool {
	ok := false
	l.withBot(func(b *Bot) { ok = b.active(room) })
	return ok
}

func (l *Live) lock(room string) *sync.Mutex {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.locks[room] == nil {
		l.locks[room] = &sync.Mutex{}
	}
	return l.locks[room]
}

func (l *Live) sleep(d time.Duration) {
	select {
	case <-l.ctx.Done():
	case <-time.After(d):
	}
}

func nowMS() int64 { return time.Now().UnixMilli() }

func errType(err error) string { return fmt.Sprintf("%T", err) }

// LoadStateFile reads state.json; a missing file is a fresh state.
func LoadStateFile(path string) (*State, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return NewState(), nil
	}
	if err != nil {
		return nil, err
	}
	return ParseState(raw)
}

// Run syncs forever. Like Python's serve, nothing is handled until the first
// (full state) sync has finished.
func (l *Live) Run(ctx context.Context) error {
	state, err := l.init(ctx)
	if err != nil {
		return err
	}
	return l.Crypto.Sync(ctx, func(resp *mautrix.RespSync, first bool) {
		if first {
			l.start(state)
			return
		}
		l.onSync(resp)
	})
}

func (l *Live) init(ctx context.Context) (*State, error) {
	l.ctx = ctx
	l.rooms = NewRooms()
	l.tl = &LiveTimeline{API: l.API, Decrypt: func(room string, raw RawEvent) (*TextEvent, error) {
		return l.decrypt(room, raw, false)
	}}
	l.selfSenders = map[string]bool{l.UserID: true}
	for _, s := range l.Cfg.SelfSenders {
		l.selfSenders[s] = true
	}
	l.tasks = map[string]bool{}
	l.locks = map[string]*sync.Mutex{}
	l.audited = map[string]bool{}
	l.requested = map[string]bool{}
	state, err := LoadStateFile(l.StatePath)
	if err != nil {
		return nil, fmt.Errorf("state: %w", err)
	}
	return state, nil
}

func (l *Live) start(state *State) {
	l.startedMS = nowMS()
	bot := &Bot{
		Cfg: l.Cfg, UserID: l.UserID, SelfSenders: l.selfSenders, State: state,
		TL: l.tl, Actor: l.actor(), Decider: unlockingDecider{inner: l.Decider, mu: &l.big},
		Rooms: l.rooms, ListingsPath: l.ListingsPath, Log: l.Log, StartedMS: l.startedMS,
		VerifyLiveRoom: func(room string) bool {
			ok, err := l.verify(room)
			return err == nil && ok
		},
	}
	bot.Persist = func() error { return WriteAtomic(l.StatePath, bot.State) }
	// Called with the bot lock held: let other chats go on while waiting.
	bot.Sleep = func(d time.Duration) {
		l.big.Unlock()
		defer l.big.Lock()
		l.sleep(d)
	}
	if l.Floors != nil {
		bot.Floors = l.Floors.Get
	}
	bot.Init()
	l.big.Lock()
	l.bot = bot
	if bot.State.UnansweredAlertSince == 0 {
		bot.State.UnansweredAlertSince = l.startedMS
		bot.persist()
	}
	l.big.Unlock()
	oneShot := filepath.Join(filepath.Dir(l.StatePath), "one-shot-reply.json")
	if _, err := os.Lstat(oneShot); err == nil {
		go l.replyOnce(oneShot)
	}
	go l.manualRequests(filepath.Join(filepath.Dir(l.StatePath), "manual-replies"))
	go l.reconcile()
	sending := "disabled"
	if l.Cfg.SendEnabled {
		sending = "enabled"
	}
	l.Log.Info("Marketplace live event handler ready; sending " + sending + "; bounded pending recovery")
}

func (l *Live) actor() Actor {
	if l.Actor != nil {
		return l.Actor
	}
	return &LiveActor{l: l}
}

func (l *Live) verify(room string) (bool, error) {
	l.verifyMu.Lock()
	defer l.verifyMu.Unlock()
	return l.rooms.Verify(l.tl, l.Cfg.MarketplaceSpaceID, room)
}

// decrypt mirrors LiveReplies.decrypt: the device's own keys, then the key backup.
func (l *Live) decrypt(room string, raw RawEvent, logFailures bool) (*TextEvent, error) {
	text, err := l.Crypto.Decrypt(l.ctx, room, raw)
	if err == nil {
		return text, nil
	}
	if logFailures {
		l.Log.Info("Local key unavailable", "error_type", errType(err))
	}
	if l.Backup == nil {
		return nil, err
	}
	text, err = l.Backup.Decrypt(room, raw)
	if err != nil {
		if logFailures {
			l.Log.Warn("Marketplace key not yet available", "error_type", errType(err))
		}
		return nil, err
	}
	return text, nil
}

func (l *Live) requestKey(room string, raw RawEvent) {
	session, _ := raw.Content["session_id"].(string)
	l.mu.Lock()
	done := l.requested[session]
	l.requested[session] = true
	l.mu.Unlock()
	if done {
		return
	}
	ctx, cancel := context.WithTimeout(l.ctx, 5*time.Second)
	defer cancel()
	if err := l.Crypto.RequestKey(ctx, room, raw); err != nil {
		l.Log.Warn("Marketplace room key request failed", "error_type", errType(err))
		return
	}
	l.Log.Info("Requested missing Marketplace room key from account devices")
}

func toRawEvent(v any) (RawEvent, bool) {
	var out RawEvent
	data, err := json.Marshal(v)
	if err != nil {
		return out, false
	}
	return out, json.Unmarshal(data, &out) == nil
}

func (l *Live) onSync(resp *mautrix.RespSync) {
	now := nowMS()
	for roomID, info := range resp.Rooms.Join {
		room := string(roomID)
		if !l.Crypto.Encrypted(l.ctx, room) {
			continue
		}
		// A new bridge room may have had its first buyer message before we joined.
		newJoin := false
		all := append(append([]*event.Event{}, info.State.Events...), info.Timeline.Events...)
		for _, evt := range all {
			raw, ok := toRawEvent(evt)
			if !ok || raw.Type != "m.room.member" || raw.StateKey == nil || *raw.StateKey != l.UserID {
				continue
			}
			ts := raw.OriginServerTS
			if raw.Content["membership"] == "join" && max(l.startedMS, now-MaxMessageAgeMS) <= ts && ts <= now+15000 {
				newJoin = true
			}
		}
		if newJoin {
			go l.recoverNewJoin(room)
		}
		for _, evt := range info.Timeline.Events {
			if raw, ok := toRawEvent(evt); ok {
				l.offerDecrypting(room, raw)
			}
		}
	}
}

// offerDecrypting is what nio's event callback saw: a decrypted text, or a
// megolm event it could not yet open. Other messages are not offered.
func (l *Live) offerDecrypting(room string, raw RawEvent) {
	if !isMessageType(raw.Type) {
		return
	}
	if !(strings.HasPrefix(raw.Sender, "@facebook_") || l.selfSenders[raw.Sender]) {
		return
	}
	now := nowMS()
	if !(max(l.startedMS, now-MaxMessageAgeMS) <= raw.OriginServerTS && raw.OriginServerTS <= now+15000) {
		return
	}
	var text *TextEvent
	if raw.Type == "m.room.message" {
		if text = textFromContent(raw, raw.Content); text == nil {
			return
		}
	} else if t, err := l.Crypto.Decrypt(l.ctx, room, raw); err == nil {
		if t == nil {
			return
		}
		text = t
	}
	l.offer(room, raw, text, false)
}

// offer mirrors LiveReplies.offer. text is nil for a megolm event that could
// not be opened yet; process keeps trying.
func (l *Live) offer(room string, raw RawEvent, text *TextEvent, recovery bool) {
	if !isMessageType(raw.Type) || raw.EventID == "" {
		return
	}
	now := nowMS()
	earliest := max(l.startedMS, now-MaxMessageAgeMS)
	if recovery {
		earliest = now - RecoveryMaxAgeMS
	}
	if !(earliest <= raw.OriginServerTS && raw.OriginServerTS <= now+15000) {
		return
	}
	if !l.Crypto.Encrypted(l.ctx, room) {
		return
	}
	if !(strings.HasPrefix(raw.Sender, "@facebook_") || l.selfSenders[raw.Sender]) {
		return
	}
	seen := false
	l.withBot(func(b *Bot) { seen = b.HasSeen(raw.EventID) })
	l.mu.Lock()
	if seen || l.tasks[raw.EventID] {
		l.mu.Unlock()
		return
	}
	l.tasks[raw.EventID] = true
	l.mu.Unlock()
	go func() {
		defer func() {
			if r := recover(); r != nil {
				l.Log.Error("Marketplace event failed closed (panic)", "panic", fmt.Sprint(r))
			}
			l.mu.Lock()
			delete(l.tasks, raw.EventID)
			l.mu.Unlock()
		}()
		l.process(room, raw, text, recovery)
	}()
}

func (l *Live) recoverNewJoin(room string) {
	ok := false
	for i := 0; i < 5 && !ok; i++ {
		if v, err := l.verify(room); err == nil && v {
			ok = true
			break
		}
		l.sleep(3 * time.Second)
	}
	if !ok || !l.active(room) {
		return
	}
	events, err := l.API.FilteredMessages(room, 50, []string{"m.room.message", "m.room.encrypted"})
	if err != nil {
		l.Log.Error("Marketplace new-room recovery failed closed", "error_type", errType(err))
		return
	}
	for i := len(events) - 1; i >= 0; i-- {
		l.offerDecrypting(room, events[i]) // the original freshness and dedup gates
	}
	l.Log.Info("Checked fresh events from newly joined Marketplace room")
}

// process mirrors LiveReplies.process.
func (l *Live) process(room string, raw RawEvent, text *TextEvent, recovery bool) {
	deadline := raw.OriginServerTS + MaxMessageAgeMS
	if recovery {
		deadline = raw.OriginServerTS + RecoveryMaxAgeMS
	}
	verified := false
	for nowMS() < deadline && l.ctx.Err() == nil {
		ok, err := l.verify(room)
		if err != nil {
			l.Log.Warn("Marketplace membership not yet verified", "error_type", errType(err))
		}
		if ok {
			verified = true
			break
		}
		if nowMS()-raw.OriginServerTS > 15000 {
			l.Log.Debug("Ignored bridge event: not a verified Marketplace room")
			return
		}
		l.sleep(3 * time.Second)
	}
	if !verified {
		return
	}
	if !l.active(room) {
		l.Log.Info("Skipped Marketplace event: listing inactive or unverified")
		return
	}
	if text == nil {
		l.Log.Info("Fresh Marketplace message awaiting decryption")
		requested := false
		for {
			if nowMS() >= deadline || l.ctx.Err() != nil {
				l.Log.Warn("Skipped Marketplace event: key unavailable before expiry")
				return
			}
			if !l.active(room) {
				return
			}
			t, err := l.decrypt(room, raw, true)
			if err == nil {
				if t == nil {
					return // opened, but not a text message
				}
				text = t
				l.Log.Info("Recovered fresh Marketplace message")
				break
			}
			if !requested {
				requested = true
				l.requestKey(room, raw)
			}
			l.sleep(5 * time.Second)
		}
	}
	// Serialize per conversation.
	lock := l.lock(room)
	lock.Lock()
	defer lock.Unlock()
	l.withBot(func(b *Bot) {
		if !b.active(room) {
			return
		}
		l.mu.Lock()
		audited := l.audited[room]
		l.mu.Unlock()
		if !audited {
			if !b.DetectManualHistory([]string{room}) {
				return
			}
			l.mu.Lock()
			l.audited[room] = true
			l.mu.Unlock()
		}
		if _, err := b.HandleEvent(room, text, recovery); err != nil {
			l.Log.Error("Marketplace event failed closed", "error_type", errType(err))
		}
	})
}

func (l *Live) reconcile() {
	for l.ctx.Err() == nil {
		func() {
			defer func() {
				if r := recover(); r != nil {
					l.Log.Error("Marketplace reconciliation failed (panic); will retry", "panic", fmt.Sprint(r))
				}
			}()
			l.recoverPending()
		}()
		l.sleep(RecoveryIntervalSeconds * time.Second)
	}
}

// recoverPending mirrors recover_pending: undelivered handovers, the newest
// missed buyer message per room, and unanswered new chats.
func (l *Live) recoverPending() {
	if err := l.rooms.Refresh(l.tl, l.Cfg.MarketplaceSpaceID, l.Log); err != nil {
		l.Log.Error("Marketplace reconciliation failed; will retry", "error_type", errType(err))
		return
	}
	var pending []string
	l.withBot(func(b *Bot) {
		for room, record := range b.State.Handovers {
			if l.Cfg.HandoverRoomID != "" && record.NotificationEventID == "" {
				pending = append(pending, room)
			}
		}
	})
	sort.Strings(pending)
	for _, room := range pending {
		lock := l.lock(room)
		lock.Lock()
		l.withBot(func(b *Bot) {
			if _, err := b.DeliverHandover(room); err != nil {
				l.Log.Warn("Marketplace handover delivery failed; will retry")
			}
		})
		lock.Unlock()
	}
	for _, room := range l.rooms.List() {
		if !l.Crypto.Encrypted(l.ctx, room) || !l.active(room) {
			continue
		}
		batch, _, err := l.API.Messages(room, 25, "")
		if err != nil {
			l.Log.Error("Marketplace pending-room check failed", "error_type", errType(err))
			continue
		}
		var messages []RawEvent
		for _, e := range batch {
			if isMessageType(e.Type) {
				messages = append(messages, e)
			}
		}
		// Only the newest buyer message (ignoring known transport prompts) is
		// eligible; never walk past a seller reply or an unknown message.
		for i := 0; i < len(messages) && i < 4; i++ {
			raw := messages[i]
			age := nowMS() - raw.OriginServerTS
			if l.selfSenders[raw.Sender] || !strings.HasPrefix(raw.Sender, "@facebook_") ||
				age < -15000 || age > RecoveryMaxAgeMS || raw.Type != "m.room.encrypted" {
				break
			}
			text, err := l.decrypt(room, raw, false)
			if err != nil || text == nil {
				l.offer(room, raw, nil, true) // let the key-recovery path try it
				break
			}
			if BridgeFollowupPrompts[pyStrip(text.Body)] {
				continue
			}
			l.offer(room, raw, text, true)
			break
		}
	}
	rooms := l.rooms.List()
	for _, room := range rooms {
		lock := l.lock(room)
		if !lock.TryLock() { // a decision is in progress; check again next pass
			continue
		}
		l.mu.Lock()
		busy := make(map[string]bool, len(l.tasks))
		for id := range l.tasks {
			busy[id] = true
		}
		l.mu.Unlock()
		l.withBot(func(b *Bot) {
			if _, err := b.AlertIfUnanswered(room, busy); err != nil {
				l.Log.Error("Unanswered chat alert failed; will retry", "error_type", errType(err))
			}
		})
		lock.Unlock()
	}
	l.Log.Info(fmt.Sprintf("Marketplace pending reconciliation checked %d verified rooms", len(rooms)))
}

// ManualRequest is what `--manual-reply` writes for the running service.
type ManualRequest struct {
	RoomID    string  `json:"room_id"`
	EventID   *string `json:"event_id"`
	Choice    *string `json:"choice"`
	DryRun    bool    `json:"dry_run"`
	CreatedAt float64 `json:"created_at"`
}

// manualRequests mirrors LiveReplies.manual_requests.
func (l *Live) manualRequests(dir string) {
	for l.ctx.Err() == nil {
		matches, _ := filepath.Glob(filepath.Join(dir, "*.request.json"))
		sort.Strings(matches)
		for _, request := range matches {
			base := strings.TrimSuffix(request, ".request.json")
			claimed, result := base+".request.claimed", base+".result.json"
			info, err := os.Lstat(request)
			if err != nil || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0o077 != 0 {
				continue
			}
			if _, err := os.Lstat(claimed); err == nil {
				continue
			}
			if err := os.Rename(request, claimed); err != nil {
				continue
			}
			outcome, err := l.manualRequest(claimed)
			if err != nil {
				l.Log.Error("Manual Marketplace request failed", "error_type", errType(err))
				outcome = map[string]any{"status": "error", "reason": errType(err)}
			}
			if err := WriteAtomic(result, outcome); err != nil {
				l.Log.Error("Could not write the manual request result", "error_type", errType(err))
			}
		}
		l.sleep(time.Second)
	}
}

func (l *Live) manualRequest(path string) (map[string]any, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var req ManualRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	age := float64(time.Now().UnixNano())/1e9 - req.CreatedAt
	if age < 0 || age > ManualRequestMaxAgeSeconds {
		return map[string]any{"status": "expired"}, nil
	}
	eventID, choice := "", ""
	if req.EventID != nil {
		eventID = *req.EventID
	}
	if req.Choice != nil {
		choice = *req.Choice
	}
	return l.ManualReply(req.RoomID, eventID, choice, req.DryRun)
}

// ManualReply mirrors LiveReplies.manual_reply.
func (l *Live) ManualReply(room, eventID, choice string, dryRun bool) (map[string]any, error) {
	if ok, err := l.verify(room); err != nil {
		return nil, err
	} else if !ok {
		return map[string]any{"status": "not_marketplace"}, nil
	}
	lock := l.lock(room)
	lock.Lock()
	defer lock.Unlock()
	var available Availability
	l.withBot(func(b *Bot) { _, available = b.ListingForRoom(room) })
	if available != Available {
		if available == Unknown {
			return map[string]any{"status": "listing_unverified"}, nil
		}
		return map[string]any{"status": "listing_inactive"}, nil
	}
	if eventID == "" {
		batch, _, err := l.API.Messages(room, 25, "")
		if err != nil {
			return nil, err
		}
		for _, e := range batch {
			if isMessageType(e.Type) {
				eventID = e.EventID
				break
			}
		}
		if eventID == "" {
			return map[string]any{"status": "no_message"}, nil
		}
	}
	attemptID := AttemptID(room, eventID)
	previous := ""
	l.withBot(func(b *Bot) { previous = b.State.Attempts[attemptID] })
	if previous != "" {
		status := "uncertain"
		if previous == "sent" {
			status = "already_sent"
		}
		return map[string]any{"status": status, "event_id": eventID}, nil
	}
	raw, err := l.API.Event(room, eventID)
	if err != nil {
		return nil, err
	}
	if raw.Type != "m.room.encrypted" || raw.EventID != eventID ||
		!strings.HasPrefix(raw.Sender, "@facebook_") || l.selfSenders[raw.Sender] {
		return map[string]any{"status": "not_buyer_message"}, nil
	}
	msg, err := l.decrypt(room, raw, true)
	if err != nil || msg == nil || msg.EventID != eventID {
		return map[string]any{"status": "cannot_decrypt"}, nil
	}
	if dryRun {
		var preview *Outcome
		l.withBot(func(b *Bot) {
			preview, err = b.Handle(room, msg, HandleOpts{Replay: true, DryRun: true, ManualChoice: choice})
		})
		if err != nil {
			l.Log.Error("Manual inference failed", "error_type", errType(err))
			return map[string]any{"status": "inference_error", "reason": errType(err), "event_id": eventID}, nil
		}
		out := map[string]any{"event_id": eventID, "status": "would_not_reply"}
		switch preview.Action {
		case "would_reply":
			out["status"], out["choice"], out["body"] = "would_reply", preview.Key, preview.Body
		case "would_notify":
			out["status"] = "would_notify"
			if preview.PickupAddress != "" {
				out["pickup_address"] = preview.PickupAddress
			}
		}
		if preview.FloorFrom != "" {
			out["floor_from"] = preview.FloorFrom
		}
		return out, nil
	}
	var outcome *Outcome
	var notified, attempt string
	l.withBot(func(b *Bot) {
		b.DetectManualHistory([]string{room})
		outcome, err = b.Handle(room, msg, HandleOpts{Replay: true, ManualChoice: choice})
		if h := b.State.Handovers[room]; h != nil {
			notified = h.NotificationEventID
		}
		attempt = b.State.Attempts[attemptID]
	})
	if err != nil {
		return nil, err
	}
	if notified != "" {
		return map[string]any{"status": "notified", "event_id": eventID, "notification_event_id": notified}, nil
	}
	var replyID any
	status := "no_send"
	if outcome != nil && outcome.Action == "reply" && outcome.EventID != "" {
		replyID, status = outcome.EventID, "sent"
	} else if attempt != "" {
		status = "uncertain"
	}
	return map[string]any{"status": status, "event_id": eventID, "reply_event_id": replyID}, nil
}

type replayTarget struct {
	RoomID    string      `json:"room_id"`
	EventID   string      `json:"event_id"`
	Sender    string      `json:"sender"`
	Timestamp json.Number `json:"timestamp"`
	Body      string      `json:"body"`
}

// replyOnce mirrors reply_once_to_event.
func (l *Live) replyOnce(request string) {
	claimed := strings.TrimSuffix(request, ".json") + ".claimed"
	info, err := os.Lstat(request)
	if err != nil {
		return
	}
	if _, err := os.Lstat(claimed); err == nil || info.Mode().Perm()&0o077 != 0 || info.Mode()&os.ModeSymlink != 0 {
		l.Log.Error("Marketplace one-shot request failed: it must be private and unclaimed")
		return
	}
	if err := os.Rename(request, claimed); err != nil {
		l.Log.Error("Marketplace one-shot request failed", "error_type", errType(err))
		return
	}
	raw, err := os.ReadFile(claimed)
	if err != nil {
		l.Log.Error("Marketplace one-shot request failed", "error_type", errType(err))
		return
	}
	var targets []replayTarget
	if err := json.Unmarshal(raw, &targets); err != nil {
		var one replayTarget
		if err := json.Unmarshal(raw, &one); err != nil {
			l.Log.Error("Marketplace one-shot request failed", "error_type", errType(err))
			return
		}
		targets = []replayTarget{one}
	}
	for _, t := range targets {
		if err := l.replayTarget(t); err != nil {
			l.Log.Error("Marketplace one-shot reply failed", "error", err.Error())
		}
	}
}

func (l *Live) replayTarget(t replayTarget) error {
	if ok, err := l.verify(t.RoomID); err != nil || !ok {
		return errors.New("Marketplace room verification failed")
	}
	if !l.active(t.RoomID) {
		return nil
	}
	raw, err := l.API.Event(t.RoomID, t.EventID)
	if err != nil {
		return err
	}
	ts, _ := t.Timestamp.Int64()
	if raw.Type != "m.room.encrypted" || raw.EventID != t.EventID || raw.Sender != t.Sender || raw.OriginServerTS != ts {
		return errors.New("Marketplace one-shot event did not match")
	}
	msg, err := l.decrypt(t.RoomID, raw, true)
	if err != nil || msg == nil || msg.Body != t.Body {
		return errors.New("Marketplace one-shot message could not be confirmed")
	}
	lock := l.lock(t.RoomID)
	lock.Lock()
	defer lock.Unlock()
	status := ""
	l.withBot(func(b *Bot) {
		b.DetectManualHistory([]string{t.RoomID})
		if _, err = b.Handle(t.RoomID, msg, HandleOpts{Replay: true}); err != nil {
			return
		}
		status = b.State.Attempts[AttemptID(t.RoomID, t.EventID)]
	})
	if err != nil {
		return err
	}
	if status == "" {
		status = "no send"
	}
	l.Log.Info("Marketplace one-shot " + t.EventID + ": " + status)
	return nil
}

// LiveTimeline reads Matrix for the bot, opening messages with the device's
// keys or the key backup.
type LiveTimeline struct {
	API     *MatrixAPI
	Decrypt func(room string, raw RawEvent) (*TextEvent, error)
}

func (t *LiveTimeline) Raw(room string, limit int, from string) ([]RawEvent, string, error) {
	return t.API.Messages(room, limit, from)
}

func (t *LiveTimeline) Texts(room string, limit int, filtered bool) ([]*TextEvent, error) {
	var events []RawEvent
	var err error
	if filtered {
		events, err = t.API.FilteredMessages(room, limit, []string{"m.room.message", "m.room.encrypted"})
	} else {
		events, _, err = t.API.Messages(room, limit, "")
	}
	if err != nil {
		return nil, err
	}
	var out []*TextEvent
	for _, e := range events {
		if !isMessageType(e.Type) {
			continue
		}
		if text, err := t.Decrypt(room, e); err == nil && text != nil {
			out = append(out, text)
		}
	}
	return out, nil
}

func (t *LiveTimeline) State(room string) ([]StateEvent, error) { return t.API.State(room) }

// LiveActor sends for real: encrypted replies from the bot's device, and
// pings from the notification account.
type LiveActor struct{ l *Live }

func (a *LiveActor) SendText(room, body, txn string) (string, error) {
	ctx, cancel := context.WithTimeout(a.l.ctx, 90*time.Second)
	defer cancel()
	return a.l.Crypto.SendText(ctx, room, body, txn)
}

func (a *LiveActor) notifier(owner string) (string, error) {
	if a.l.Notify == nil {
		return "", errors.New("the notification account is not configured")
	}
	var who struct {
		UserID string `json:"user_id"`
	}
	if err := a.l.Notify.Request(http.MethodGet, "account/whoami", nil, &who); err != nil {
		return "", err
	}
	if who.UserID == "" || who.UserID == owner || strings.HasPrefix(who.UserID, "@facebook") {
		return "", errors.New("unexpected notification account")
	}
	return who.UserID, nil
}

func isHTTP(err error, code int) bool {
	var he *HTTPError
	return errors.As(err, &he) && he.Code == code
}

func loudActions() []any {
	return []any{"notify", map[string]any{"set_tweak": "sound", "value": "default"}}
}

// SellerPing mirrors send_seller_ping: unmute the buyer's chat and ping the
// seller there. Nothing reaches the buyer: the notice comes from an account
// with no bridge login.
func (a *LiveActor) SellerPing(room, owner, buyerEvent, txn, body string) (string, error) {
	seller, request := a.l.Seller, a.l.Notify
	bot, err := a.notifier(owner)
	if err != nil {
		return "", err
	}
	quoted := url.PathEscape(room)
	var members struct {
		Joined map[string]any `json:"joined"`
	}
	if err := seller.Request(http.MethodGet, RoomPath(room, "joined_members"), nil, &members); err != nil {
		return "", err
	}
	if _, ok := members.Joined[bot]; !ok {
		err := seller.Request(http.MethodPost, RoomPath(room, "invite"), map[string]any{"user_id": bot}, nil)
		if err != nil && !isHTTP(err, 403) { // already invited by an interrupted attempt
			return "", err
		}
		if err := request.Request(http.MethodPost, "join/"+quoted, map[string]any{}, nil); err != nil {
			return "", err
		}
	}
	// Element mutes a room with an override rule named after it.
	err = seller.Request(http.MethodDelete, "pushrules/global/override/"+quoted, nil, nil)
	if err != nil && !isHTTP(err, 404) {
		return "", err
	}
	err = seller.Request(http.MethodPut, "pushrules/global/room/"+quoted, map[string]any{"actions": loudActions()}, nil)
	if err != nil {
		return "", err
	}
	// Notices are silent by default; let only this marked one through.
	rule := map[string]any{
		"conditions": []any{
			map[string]any{"kind": "event_match", "key": "sender", "pattern": bot},
			map[string]any{"kind": "event_property_is", "key": "content." + BuyerReadyKey, "value": true},
		},
		"actions": append(loudActions(), map[string]any{"set_tweak": "highlight"}),
	}
	if err := seller.Request(http.MethodPut, "pushrules/global/override/"+BuyerReadyRule, rule, nil); err != nil {
		return "", err
	}
	content := map[string]any{
		"msgtype": "m.notice", "body": body, "m.mentions": map[string]any{"user_ids": []string{owner}},
		BuyerReadyKey:  true,
		"m.relates_to": map[string]any{"m.in_reply_to": map[string]any{"event_id": buyerEvent}},
	}
	return sendNotice(request, room, txn, content)
}

func sendNotice(api *MatrixAPI, room, txn string, content map[string]any) (string, error) {
	var result struct {
		EventID string `json:"event_id"`
	}
	if err := api.Request(http.MethodPut, RoomPath(room, "send/m.room.message/"+url.PathEscape(txn)), content, &result); err != nil {
		return "", err
	}
	if result.EventID == "" {
		return "", errors.New("notification not acknowledged")
	}
	return result.EventID, nil
}

// HandoverNotification mirrors send_handover_notification: a mention in the
// private, unencrypted room that holds only the seller and the notifier.
func (a *LiveActor) HandoverNotification(room, owner, txn, body string) (string, error) {
	bot, err := a.notifier(owner)
	if err != nil {
		return "", err
	}
	var state []StateEvent
	if err := a.l.Notify.Request(http.MethodGet, RoomPath(room, "state"), nil, &state); err != nil {
		return "", err
	}
	members := map[string]bool{}
	inviteOnly, encrypted := false, false
	for _, e := range state {
		switch e.Type {
		case "m.room.member":
			if m := e.Content["membership"]; (m == "join" || m == "invite") && e.StateKey != nil {
				members[*e.StateKey] = true
			}
		case "m.room.encryption":
			encrypted = true
		case "m.room.join_rules":
			inviteOnly = inviteOnly || e.Content["join_rule"] == "invite"
		}
	}
	if len(members) != 2 || !members[owner] || !members[bot] || encrypted {
		return "", errors.New("unexpected handover notification room")
	}
	if !inviteOnly {
		return "", errors.New("handover notification room is not invite-only")
	}
	content := map[string]any{"msgtype": "m.text", "body": body, "m.mentions": map[string]any{"user_ids": []string{owner}}}
	return sendNotice(a.l.Notify, room, txn, content)
}
