package chatterbox

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// PythonWatcher follows the live Python service's state.json, read-only,
// keeping recent snapshots so the shadow can see the state as it was just
// before Python acted on an event.
type PythonWatcher struct {
	Path string
	Log  *slog.Logger

	mu       sync.Mutex
	lastHash [32]byte
	snaps    []pySnap
}

type pySnap struct {
	at    time.Time
	state *State
	seen  map[string]bool
}

const maxSnaps = 240

func (w *PythonWatcher) Poll() error {
	raw, err := os.ReadFile(w.Path)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(raw)
	w.mu.Lock()
	defer w.mu.Unlock()
	if sum == w.lastHash {
		return nil
	}
	state, err := ParseState(raw)
	if err != nil {
		return err // half-written files cannot happen (atomic replace), but stay safe
	}
	seen := make(map[string]bool, len(state.Seen))
	for _, id := range state.Seen {
		seen[id] = true
	}
	w.lastHash = sum
	w.snaps = append(w.snaps, pySnap{at: time.Now(), state: state, seen: seen})
	if len(w.snaps) > maxSnaps {
		w.snaps = w.snaps[len(w.snaps)-maxSnaps:]
	}
	return nil
}

func (w *PythonWatcher) Run(stop <-chan struct{}) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		if err := w.Poll(); err != nil {
			w.Log.Warn("Could not read the Python state", "error", err.Error())
		}
		select {
		case <-stop:
			return
		case <-t.C:
		}
	}
}

func (w *PythonWatcher) current() *pySnap {
	if len(w.snaps) == 0 {
		return nil
	}
	return &w.snaps[len(w.snaps)-1]
}

// Current returns a copy of Python's latest state.
func (w *PythonWatcher) Current() *State {
	w.mu.Lock()
	defer w.mu.Unlock()
	if s := w.current(); s != nil {
		return s.state.Clone()
	}
	return NewState()
}

// Echoes returns the event IDs Python sent or posted as notifications.
func (w *PythonWatcher) Echoes() map[string]bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := map[string]bool{}
	s := w.current()
	if s == nil {
		return out
	}
	for id := range s.state.BotEchoes {
		out[id] = true
	}
	for _, h := range s.state.Handovers {
		if h.NotificationEventID != "" {
			out[h.NotificationEventID] = true
		}
	}
	for _, a := range s.state.UnansweredAlerts {
		if a.NotificationEventID != "" {
			out[a.NotificationEventID] = true
		}
	}
	return out
}

func mentions(s *pySnap, room, eventID string) bool {
	if s.seen[eventID] {
		return true
	}
	if _, ok := s.state.Attempts[AttemptID(room, eventID)]; ok {
		return true
	}
	if h := s.state.Handovers[room]; h != nil && h.EventID == eventID {
		return true
	}
	return false
}

// Before returns Python's state as it was before it acted on the event.
func (w *PythonWatcher) Before(room, eventID string) *State {
	w.mu.Lock()
	var base *State
	for i := range w.snaps {
		if mentions(&w.snaps[i], room, eventID) {
			base = w.snaps[max(i-1, 0)].state.Clone()
			break
		}
	}
	if base == nil {
		if s := w.current(); s != nil {
			base = s.state.Clone()
		} else {
			base = NewState()
		}
	}
	w.mu.Unlock()
	// Remove anything of this event that is already there.
	seen := base.Seen[:0]
	for _, id := range base.Seen {
		if id != eventID {
			seen = append(seen, id)
		}
	}
	base.Seen = seen
	attempt := AttemptID(room, eventID)
	if base.Attempts[attempt] == "sent" && len(base.RepliesSent[room]) > 0 {
		base.RepliesSent[room] = base.RepliesSent[room][:len(base.RepliesSent[room])-1]
	}
	delete(base.Attempts, attempt)
	if h := base.Handovers[room]; h != nil && h.EventID == eventID {
		delete(base.Handovers, room)
	}
	return base
}

// Done reports whether Python has made its decision on the event.
func (w *PythonWatcher) Done(room, eventID string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.current()
	return s != nil && mentions(s, room, eventID)
}

// Final reports whether Python has finished with the event.
func (w *PythonWatcher) Final(room, eventID string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.current()
	if s == nil {
		return false
	}
	if s.seen[eventID] || s.state.Attempts[AttemptID(room, eventID)] == "sent" {
		return true
	}
	h := s.state.Handovers[room]
	return h != nil && h.EventID == eventID && h.NotificationEventID != ""
}

// PythonOutcome describes what Python did with one event.
func PythonOutcome(before, after *State, room, eventID string) *Outcome {
	if h := after.Handovers[room]; h != nil && h.EventID == eventID {
		return &Outcome{Action: "handover", Reason: "address " + h.Address}
	}
	switch after.Attempts[AttemptID(room, eventID)] {
	case "sent":
		key := ""
		prior := len(before.RepliesSent[room])
		for _, k := range after.RepliesSent[room][min(prior, len(after.RepliesSent[room])):] {
			if k != "pickup_address" {
				key = k
			}
		}
		return &Outcome{Action: "reply", Key: key}
	case "started":
		return &Outcome{Action: "reply", Reason: "send outcome uncertain"}
	}
	if !before.IsManual(room) && after.IsManual(room) {
		return &Outcome{Action: "manual_room"}
	}
	return &Outcome{Action: "none"}
}

// ShadowAction is one thing the shadow would have done.
type ShadowAction struct {
	Kind string `json:"kind"`
	Room string `json:"room"`
	To   string `json:"to,omitempty"`
	Txn  string `json:"txn"`
	Body string `json:"body"`
}

// ShadowActor logs would-be actions and never touches Matrix.
type ShadowActor struct {
	Log     *slog.Logger
	mu      sync.Mutex
	Actions []ShadowAction
}

func (a *ShadowActor) record(act ShadowAction) string {
	a.mu.Lock()
	a.Actions = append(a.Actions, act)
	a.mu.Unlock()
	a.Log.Info("SHADOW would "+act.Kind, "room", act.Room, "to", act.To, "txn", act.Txn, "text", act.Body)
	return "$shadow-" + act.Txn
}

func (a *ShadowActor) SendText(room, body, txn string) (string, error) {
	return a.record(ShadowAction{Kind: "send to buyer", Room: room, Txn: txn, Body: body}), nil
}

func (a *ShadowActor) SellerPing(room, owner, buyerEvent, txn, body string) (string, error) {
	return a.record(ShadowAction{Kind: "ping seller in chat", Room: room, To: buyerEvent, Txn: txn, Body: body}), nil
}

func (a *ShadowActor) HandoverNotification(handoverRoom, owner, txn, body string) (string, error) {
	return a.record(ShadowAction{Kind: "post handover notice", Room: handoverRoom, Txn: txn, Body: body}), nil
}

// ShadowTimeline reads Matrix through a read-only client, decrypting with
// the key backup, and hides events that the live service could not yet
// have seen when it made its decision.
type ShadowTimeline struct {
	API     *MatrixAPI
	Decrypt *BackupDecryptor
	Hidden  func(RawEvent) bool
}

const hiddenSlack = 20

func (t *ShadowTimeline) keep(events []RawEvent, limit int) []RawEvent {
	out := make([]RawEvent, 0, len(events))
	for _, e := range events {
		if t.Hidden != nil && t.Hidden(e) {
			continue
		}
		out = append(out, e)
		if len(out) == limit {
			break
		}
	}
	return out
}

func (t *ShadowTimeline) Raw(room string, limit int, from string) ([]RawEvent, string, error) {
	events, end, err := t.API.Messages(room, limit+hiddenSlack, from)
	if err != nil {
		return nil, "", err
	}
	return t.keep(events, limit), end, nil
}

func (t *ShadowTimeline) Texts(room string, limit int, filtered bool) ([]*TextEvent, error) {
	var events []RawEvent
	var err error
	if filtered {
		events, err = t.API.FilteredMessages(room, limit+hiddenSlack, []string{"m.room.message", "m.room.encrypted"})
	} else {
		events, _, err = t.API.Messages(room, limit+hiddenSlack, "")
	}
	if err != nil {
		return nil, err
	}
	var out []*TextEvent
	for _, e := range t.keep(events, limit) {
		if !isMessageType(e.Type) {
			continue
		}
		text, err := t.Decrypt.Decrypt(room, e)
		if err == nil && text != nil {
			out = append(out, text)
		}
	}
	return out, nil
}

func (t *ShadowTimeline) State(room string) ([]StateEvent, error) { return t.API.State(room) }

// PythonStartedMS reads when the live service started, for its freshness gate.
func PythonStartedMS(unit string) int64 {
	out, err := exec.Command("systemctl", "show", "-p", "ExecMainStartTimestamp", "--value", unit).Output()
	if err != nil {
		return 0
	}
	s := strings.TrimSpace(string(out))
	for _, layout := range []string{"Mon 2006-01-02 15:04:05 MST", "Mon 2006-01-02 15:04:05 -0700"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UnixMilli()
		}
	}
	return 0
}

// Comparison is one line of comparisons.jsonl.
type Comparison struct {
	At      time.Time      `json:"at"`
	Kind    string         `json:"kind"` // event or unanswered_alert
	Room    string         `json:"room"`
	Listing string         `json:"listing"`
	EventID string         `json:"event_id"`
	Sender  string         `json:"sender,omitempty"`
	Message string         `json:"message,omitempty"`
	Shadow  *Outcome       `json:"shadow"`
	Python  *Outcome       `json:"python"`
	Actions []ShadowAction `json:"would_do,omitempty"`
	Match   bool           `json:"match"`
	Note    string         `json:"note,omitempty"`
}

// SameDecision says whether the shadow decided what Python did.
func SameDecision(shadow, python *Outcome) bool {
	if shadow.FloorFrom != "" {
		// A floor price changed Glide's pick on purpose; Python has no floors,
		// so it matches when Python made Glide's pick or stayed quiet.
		return python.Action == "none" || (python.Action == "reply" && python.Key == shadow.FloorFrom)
	}
	if shadow.Action != python.Action {
		return false
	}
	return shadow.Action != "reply" || python.Key == "" || shadow.Key == python.Key
}

// AppendJSONL appends one record to a private log file.
func AppendJSONL(path string, record any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(record); err != nil {
		return err
	}
	_, err = f.Write(buf.Bytes())
	return err
}

func shortText(s string) string {
	if len([]rune(s)) > 200 {
		return string([]rune(s)[:200]) + "…"
	}
	return s
}

