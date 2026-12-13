package chatterbox

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Shadow runs the Go decision logic beside the live Python service. It only
// reads Matrix, never sends, and logs what it would have done.
type Shadow struct {
	Cfg          *Config
	UserID       string
	API          *MatrixAPI // must be read-only
	Decrypt      *BackupDecryptor
	Decider      Decider
	Watcher      *PythonWatcher
	ListingsPath string
	Dir          string
	PythonUnit   string
	Log          *slog.Logger
	PollEvery    time.Duration
	// Floors are the seller's secret lowest prices; nil means none.
	Floors *FloorStore

	rooms        *Rooms
	realTL       *ShadowTimeline
	selfSenders  map[string]bool
	mu           sync.Mutex
	known        map[string]map[string]bool
	inFlight     map[string]bool
	done         map[string]bool
	audited      map[string]bool
	locks        map[string]*sync.Mutex
	children     map[string]bool
	startupDone  bool
	alertPending map[string]pendingAlert
	pyAlerts     map[string]string
}

type pendingAlert struct {
	eventID string
	at      time.Time
}

func (s *Shadow) lock(room string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.locks[room] == nil {
		s.locks[room] = &sync.Mutex{}
	}
	return s.locks[room]
}

func (s *Shadow) comparisonsPath() string { return filepath.Join(s.Dir, "comparisons.jsonl") }

// Run blocks forever.
func (s *Shadow) Run() error {
	if !s.API.ReadOnly || s.API.NoticeRoom != "" {
		return fmt.Errorf("shadow mode needs a read-only Matrix client")
	}
	if s.PollEvery == 0 {
		s.PollEvery = 10 * time.Second
	}
	s.rooms = NewRooms()
	s.realTL = &ShadowTimeline{API: s.API, Decrypt: s.Decrypt}
	s.selfSenders = map[string]bool{s.UserID: true}
	for _, id := range s.Cfg.SelfSenders {
		s.selfSenders[id] = true
	}
	s.known = map[string]map[string]bool{}
	s.inFlight = map[string]bool{}
	s.done = map[string]bool{}
	s.audited = map[string]bool{}
	s.locks = map[string]*sync.Mutex{}
	s.alertPending = map[string]pendingAlert{}
	if err := s.Watcher.Poll(); err != nil {
		return fmt.Errorf("reading the Python state: %w", err)
	}
	s.pyAlerts = map[string]string{}
	for room, a := range s.Watcher.Current().UnansweredAlerts {
		s.pyAlerts[room] = a.EventID
	}
	go s.Watcher.Run(make(chan struct{}))
	if err := s.rooms.Refresh(s.realTL, s.Cfg.MarketplaceSpaceID, s.Log); err != nil {
		return err
	}
	s.Log.Info("SHADOW mode: reading only, nothing is sent", "rooms", len(s.rooms.List()))
	s.poll()
	s.startupDone = true
	lastRecovery := time.Now()
	for {
		time.Sleep(s.PollEvery)
		s.poll()
		if time.Since(lastRecovery) >= RecoveryIntervalSeconds*time.Second {
			lastRecovery = time.Now()
			s.recoveryPass()
		}
	}
}

func (s *Shadow) poll() {
	state, err := s.API.State(s.Cfg.MarketplaceSpaceID)
	if err != nil {
		s.Log.Warn("Could not read the Marketplace space", "error", err.Error())
		return
	}
	children, _ := spaceChildren(state, false)
	s.children = children
	for room := range children {
		events, _, err := s.API.Messages(room, 10, "")
		if err != nil {
			continue
		}
		s.mu.Lock()
		seen, baselined := s.known[room]
		if !baselined {
			seen = map[string]bool{}
			s.known[room] = seen
		}
		var fresh []RawEvent
		for i := len(events) - 1; i >= 0; i-- {
			e := events[i]
			if seen[e.EventID] {
				continue
			}
			seen[e.EventID] = true
			if baselined || s.startupDone {
				fresh = append(fresh, e)
			}
		}
		s.mu.Unlock()
		for _, e := range fresh {
			s.offer(room, e)
		}
	}
}

// offer mirrors LiveReplies.offer, timed as the live service would have seen it.
func (s *Shadow) offer(room string, e RawEvent) {
	if !isMessageType(e.Type) {
		return
	}
	if !(strings.HasPrefix(e.Sender, "@facebook_") || s.selfSenders[e.Sender]) {
		return
	}
	pyNow := min(e.OriginServerTS+1000, time.Now().UnixMilli())
	earliest := max(PythonStartedMS(s.PythonUnit), pyNow-MaxMessageAgeMS)
	if !(earliest <= e.OriginServerTS && e.OriginServerTS <= pyNow+15000) {
		return
	}
	s.mu.Lock()
	if s.inFlight[e.EventID] || s.done[e.EventID] {
		s.mu.Unlock()
		return
	}
	s.inFlight[e.EventID] = true
	s.mu.Unlock()
	go func() {
		defer func() {
			if r := recover(); r != nil {
				s.Log.Error("SHADOW event handling panicked", "panic", fmt.Sprint(r))
			}
			s.mu.Lock()
			delete(s.inFlight, e.EventID)
			s.done[e.EventID] = true
			s.mu.Unlock()
		}()
		s.process(room, e)
	}()
}

func (s *Shadow) process(room string, raw RawEvent) {
	log := s.Log.With("room", room, "event", raw.EventID)
	if ok, err := s.rooms.Verify(s.realTL, s.Cfg.MarketplaceSpaceID, room); err != nil || !ok {
		log.Info("Ignored bridge event: not a verified Marketplace room")
		return
	}
	probe := &Bot{Rooms: s.rooms, ListingsPath: s.ListingsPath}
	probe.Init()
	if !probe.active(room) {
		log.Info("Skipped Marketplace event: listing inactive or unverified")
		s.compare(room, raw, nil, none("listing inactive or unverified"), nil, time.Now(), "")
		return
	}
	// Python decrypts with its own device at once; the shadow may wait for
	// the key backup. That wait is not counted in the decision clock.
	var event *TextEvent
	decryptDeadline := time.Now().Add(10 * time.Minute)
	for {
		text, err := s.Decrypt.Decrypt(room, raw)
		if err == nil {
			if text == nil {
				return // not a text message: the live service ignores it too
			}
			event = text
			break
		}
		if time.Now().After(decryptDeadline) {
			log.Warn("SHADOW could not decrypt the message from the key backup", "error", err.Error())
			s.compare(room, raw, nil, none("shadow could not decrypt (backup key missing)"), nil, time.Now(), "")
			return
		}
		time.Sleep(5 * time.Second)
	}
	lock := s.lock(room)
	lock.Lock()
	defer lock.Unlock()

	anchor := time.UnixMilli(min(raw.OriginServerTS+1000, time.Now().UnixMilli()))
	start := time.Now()
	var waited time.Duration
	vnow := func() time.Time { return anchor.Add(time.Since(start) - waited) }
	var echoesAt time.Time
	var echoes map[string]bool
	hidden := func(e RawEvent) bool {
		if e.OriginServerTS > vnow().UnixMilli() {
			return true
		}
		if e.OriginServerTS > event.OriginServerTS {
			if time.Since(echoesAt) > time.Second {
				echoes, echoesAt = s.Watcher.Echoes(), time.Now()
			}
			return echoes[e.EventID]
		}
		return false
	}
	tl := &ShadowTimeline{API: s.API, Decrypt: s.Decrypt, Hidden: hidden}
	actor := &ShadowActor{Log: log}
	base := s.Watcher.Before(room, event.EventID)
	bot := &Bot{
		Cfg: s.Cfg, UserID: s.UserID, SelfSenders: s.selfSenders, State: base.Clone(),
		TL: tl, Actor: actor, Decider: s.Decider, Rooms: s.rooms, ListingsPath: s.ListingsPath,
		Log: log, StartedMS: PythonStartedMS(s.PythonUnit), Now: vnow,
		ExtraEchoes: s.Watcher.Echoes,
		Floors:      s.Floors.Get,
		VerifyLiveRoom: func(r string) bool {
			ok, err := s.rooms.Verify(s.realTL, s.Cfg.MarketplaceSpaceID, r)
			return err == nil && ok
		},
		BeforeGlide: func(r string, e *TextEvent) {
			// Let the live service finish first, so the shadow never delays it.
			t0 := time.Now()
			limit := time.Duration((s.Cfg.GlideTimeoutSeconds + ReplyGraceSeconds) * float64(time.Second))
			for !s.Watcher.Done(r, e.EventID) && time.Since(t0) < limit {
				time.Sleep(time.Second)
			}
			waited += time.Since(t0)
		},
	}
	bot.Init()
	if !s.audited[room] {
		if !bot.DetectManualHistory([]string{room}) {
			return
		}
		s.mu.Lock()
		s.audited[room] = true
		s.mu.Unlock()
	}
	outcome, err := bot.HandleEvent(room, event, false)
	if err != nil {
		log.Warn("SHADOW decision failed closed", "error", err.Error())
		if outcome == nil {
			outcome = none("error")
		}
		outcome.Reason += ": " + err.Error()
	}
	if outcome.Action == "reply" && outcome.Body != "" {
		log.Info("SHADOW decision", "action", outcome.Action, "choice", outcome.Key, "text", outcome.Body)
	} else {
		log.Info("SHADOW decision", "action", outcome.Action, "reason", outcome.Reason)
	}
	// Give the live service time to finish, then compare.
	deadline := time.Now().Add(3 * time.Minute)
	for !s.Watcher.Final(room, event.EventID) && time.Now().Before(deadline) {
		time.Sleep(2 * time.Second)
	}
	note := ""
	if outcome.FloorFrom != "" {
		note = "floor price changed Glide's " + outcome.FloorFrom
	}
	s.compare(room, raw, event, outcome, actor.Actions, time.Now(), note)
	_ = base
}

func (s *Shadow) compare(room string, raw RawEvent, event *TextEvent, shadow *Outcome, actions []ShadowAction, at time.Time, note string) {
	before := s.Watcher.Before(room, raw.EventID)
	python := PythonOutcome(before, s.Watcher.Current(), room, raw.EventID)
	c := Comparison{
		At: at, Kind: "event", Room: room, Listing: s.rooms.Name(room), EventID: raw.EventID,
		Sender: raw.Sender, Shadow: shadow, Python: python, Actions: actions,
		Match: SameDecision(shadow, python), Note: note,
	}
	if event != nil {
		c.Message = shortText(event.Body)
	}
	s.writeComparison(c)
}

func (s *Shadow) writeComparison(c Comparison) {
	verdict := "MATCH"
	if !c.Match {
		verdict = "MISMATCH"
	}
	s.Log.Info("SHADOW "+verdict, "kind", c.Kind, "room", c.Room, "listing", c.Listing, "event", c.EventID,
		"shadow", c.Shadow.Action+" "+c.Shadow.Key, "python", c.Python.Action+" "+c.Python.Key,
		"shadow_reason", c.Shadow.Reason)
	if err := AppendJSONL(s.comparisonsPath(), c); err != nil {
		s.Log.Error("Could not write comparison", "error", err.Error())
	}
}

// recoveryPass mirrors the parts of recover_pending that can act: the
// unanswered-chat alert. Pending handover redelivery needs a live send.
func (s *Shadow) recoveryPass() {
	if err := s.rooms.Refresh(s.realTL, s.Cfg.MarketplaceSpaceID, s.Log); err != nil {
		s.Log.Warn("Marketplace reconciliation failed; will retry", "error", err.Error())
		return
	}
	s.mu.Lock()
	busy := map[string]bool{}
	for id := range s.inFlight {
		busy[id] = true
	}
	s.mu.Unlock()
	current := s.Watcher.Current()
	for _, room := range s.rooms.List() {
		lock := s.lock(room)
		if !lock.TryLock() {
			continue
		}
		if _, pending := s.alertPending[room]; !pending {
			actor := &ShadowActor{Log: s.Log.With("room", room)}
			bot := s.alertBot(current.Clone(), actor)
			if ok, err := bot.AlertIfUnanswered(room, busy); err == nil && ok {
				s.alertPending[room] = pendingAlert{eventID: bot.State.UnansweredAlerts[room].EventID, at: time.Now()}
			}
		}
		lock.Unlock()
	}
	// Compare with the alerts Python actually sent.
	for room, alert := range s.Watcher.Current().UnansweredAlerts {
		if _, known := s.pyAlerts[room]; known {
			continue
		}
		s.pyAlerts[room] = alert.EventID
		pending, predicted := s.alertPending[room]
		match := predicted && pending.eventID == alert.EventID
		note := ""
		if !predicted {
			// Python may simply have been quicker: would the shadow have alerted?
			state := s.Watcher.Current()
			delete(state.UnansweredAlerts, room)
			bot := s.alertBot(state, &ShadowActor{Log: s.Log.With("room", room, "retro", true)})
			ok, _ := bot.AlertIfUnanswered(room, busy)
			match = ok && bot.State.UnansweredAlerts[room].EventID == alert.EventID
			note = "checked after Python alerted"
		}
		delete(s.alertPending, room)
		shadow := none("no alert")
		if match {
			shadow = &Outcome{Action: "alert"}
		}
		s.writeComparison(Comparison{At: time.Now(), Kind: "unanswered_alert", Room: room, Listing: s.rooms.Name(room),
			EventID: alert.EventID, Shadow: shadow, Python: &Outcome{Action: "alert"}, Match: match, Note: note})
	}
	for room, pending := range s.alertPending {
		if time.Since(pending.at) > 5*time.Minute {
			delete(s.alertPending, room)
			s.writeComparison(Comparison{At: time.Now(), Kind: "unanswered_alert", Room: room, Listing: s.rooms.Name(room),
				EventID: pending.eventID, Shadow: &Outcome{Action: "alert"}, Python: none("no alert"), Match: false})
		}
	}
	s.Log.Info(fmt.Sprintf("Marketplace pending reconciliation checked %d verified rooms", len(s.rooms.List())))
}

func (s *Shadow) alertBot(state *State, actor Actor) *Bot {
	bot := &Bot{
		Cfg: s.Cfg, UserID: s.UserID, SelfSenders: s.selfSenders, State: state, TL: s.realTL,
		Actor: actor, Decider: s.Decider, Rooms: s.rooms, ListingsPath: s.ListingsPath, Log: s.Log,
	}
	bot.Init()
	return bot
}
