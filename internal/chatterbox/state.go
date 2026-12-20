package chatterbox

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
)

// Handover is one queued buyer-ready handover (Python state "handovers").
type Handover struct {
	Txn                 string `json:"txn"`
	EventID             string `json:"event_id,omitempty"`
	Price               *int   `json:"price"`
	Address             string `json:"address,omitempty"`
	Body                string `json:"body"`
	NotificationEventID string `json:"notification_event_id,omitempty"`
	// Agreed is the offer the bot accepted (Go only), like "$40".
	Agreed string `json:"agreed,omitempty"`
}

// Alert is one unanswered-chat alert (Python state "unanswered_alerts").
type Alert struct {
	EventID             string `json:"event_id"`
	NotificationEventID string `json:"notification_event_id"`
}

// State is JSON-compatible with the Python service's state.json.
type State struct {
	ManualRooms          []string             `json:"manual_rooms"`
	LastReplyMS          map[string]int64     `json:"last_reply_ms"`
	Attempts             map[string]string    `json:"attempts"`
	Seen                 []string             `json:"seen"`
	BotEchoes            map[string]int64     `json:"bot_echoes"`
	RepliesSent          map[string][]string  `json:"replies_sent"`
	Handovers            map[string]*Handover `json:"handovers"`
	UnansweredAlerts     map[string]*Alert    `json:"unanswered_alerts"`
	UnansweredAlertSince int64                `json:"unanswered_alert_since"`
	// Negotiations is haggling over listings with a secret floor (Go only).
	Negotiations map[string]*Negotiation `json:"negotiations,omitempty"`
}

func NewState() *State {
	s := &State{}
	s.fill()
	return s
}

func (s *State) fill() {
	if s.ManualRooms == nil {
		s.ManualRooms = []string{}
	}
	if s.LastReplyMS == nil {
		s.LastReplyMS = map[string]int64{}
	}
	if s.Attempts == nil {
		s.Attempts = map[string]string{}
	}
	if s.Seen == nil {
		s.Seen = []string{}
	}
	if s.BotEchoes == nil {
		s.BotEchoes = map[string]int64{}
	}
	if s.RepliesSent == nil {
		s.RepliesSent = map[string][]string{}
	}
	if s.Handovers == nil {
		s.Handovers = map[string]*Handover{}
	}
	if s.UnansweredAlerts == nil {
		s.UnansweredAlerts = map[string]*Alert{}
	}
	if s.Negotiations == nil {
		s.Negotiations = map[string]*Negotiation{}
	}
}

// ParseState reads Python's state.json leniently (numbers may be floats).
func ParseState(raw []byte) (*State, error) {
	var loose map[string]json.RawMessage
	if err := json.Unmarshal(raw, &loose); err != nil {
		return nil, err
	}
	s := &State{}
	decode := func(key string, out any) {
		if v, ok := loose[key]; ok {
			_ = json.Unmarshal(v, out)
		}
	}
	decode("manual_rooms", &s.ManualRooms)
	decode("attempts", &s.Attempts)
	decode("seen", &s.Seen)
	decode("replies_sent", &s.RepliesSent)
	decode("handovers", &s.Handovers)
	decode("unanswered_alerts", &s.UnansweredAlerts)
	decode("negotiations", &s.Negotiations)
	numbers := func(key string) map[string]int64 {
		var m map[string]float64
		decode(key, &m)
		out := map[string]int64{}
		for k, v := range m {
			out[k] = int64(v)
		}
		return out
	}
	s.LastReplyMS = numbers("last_reply_ms")
	s.BotEchoes = numbers("bot_echoes")
	var since float64
	decode("unanswered_alert_since", &since)
	s.UnansweredAlertSince = int64(since)
	s.fill()
	return s, nil
}

// Clone returns a deep copy.
func (s *State) Clone() *State {
	raw, _ := json.Marshal(s)
	c, _ := ParseState(raw)
	return c
}

func (s *State) IsManual(room string) bool {
	for _, r := range s.ManualRooms {
		if r == room {
			return true
		}
	}
	return false
}

func (s *State) AddManual(room string) {
	if !s.IsManual(room) {
		s.ManualRooms = append(s.ManualRooms, room)
	}
	sort.Strings(s.ManualRooms)
}

// WriteAtomic mirrors write_atomic: private directory, 0600 file, compact JSON.
func WriteAtomic(path string, obj any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	raw = bytes.TrimSpace(raw)
	tmp, err := os.CreateTemp(dir, ".state-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
