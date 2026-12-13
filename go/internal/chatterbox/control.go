package chatterbox

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ListingEntry is one of the seller's listings, read without the freshness
// check that replies need: the control room only shows and names them.
type ListingEntry struct {
	Title     string
	Price     int
	Available bool
}

// ReadListings returns every listing in the bridge's snapshot, by title.
func ReadListings(path string) ([]ListingEntry, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var data map[string]any
	if err := dec.Decode(&data); err != nil {
		return nil, err
	}
	listings, _ := data["listings"].(map[string]any)
	var out []ListingEntry
	for title, v := range listings {
		item, ok := v.(map[string]any)
		if !ok {
			continue
		}
		price, ok := pyInt(item["price_nzd"])
		if !ok || price < 0 {
			continue
		}
		available, _ := item["available"].(bool)
		out = append(out, ListingEntry{Title: title, Price: int(price), Available: available})
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Title) < strings.ToLower(out[j].Title) })
	return out, nil
}

// MatchListing finds the one listing a seller means by a few words of its title.
func MatchListing(listings []ListingEntry, words string) ([]ListingEntry, bool) {
	words = strings.ToLower(strings.Join(strings.Fields(words), " "))
	if words == "" {
		return nil, false
	}
	for _, l := range listings {
		if strings.ToLower(l.Title) == words {
			return []ListingEntry{l}, true
		}
	}
	var hits []ListingEntry
	for _, l := range listings {
		title := strings.ToLower(l.Title)
		all := true
		for _, w := range strings.Fields(words) {
			all = all && strings.Contains(title, w)
		}
		if all {
			hits = append(hits, l)
		}
	}
	if len(hits) > 1 {
		var available []ListingEntry
		for _, l := range hits {
			if l.Available {
				available = append(available, l)
			}
		}
		if len(available) == 1 {
			return available, true
		}
	}
	return hits, len(hits) == 1
}

const ControlHelp = `Chatterbox floor prices. Buyers never see these unless I counter at one.
• floors: list your listings and their floors
• floor <listing words> <amount>: set a floor, e.g. "floor ssd 60"
• floor <listing words> off: remove a floor
An offer at or above the floor gets accepted and handed to you with the pickup address. A lower offer, or "best price?", gets one counter at the floor. Offers tied to delivery, swaps or several items go straight to you.`

var floorCommand = regexp.MustCompile(`(?is)^\s*floor\s+(.+?)\s+(?:\$?\s*(\d{1,7})|(off|none|clear|remove))\s*$`)

// HandleCommand runs one control-room message and returns the bot's answer.
func (c *ControlRoom) HandleCommand(body string) string {
	text := strings.TrimSpace(body)
	lower := strings.ToLower(text)
	switch lower {
	case "help", "?", "commands":
		return ControlHelp
	case "floors", "floor", "list", "prices":
		return c.listFloors()
	}
	m := floorCommand.FindStringSubmatch(text)
	if m == nil {
		return "I didn't follow that. Send \"help\" for the commands."
	}
	listings, err := ReadListings(c.ListingsPath)
	if err != nil {
		return "I can't read your listings right now, so nothing changed."
	}
	hits, ok := MatchListing(listings, m[1])
	if !ok {
		if len(hits) == 0 {
			return fmt.Sprintf("I couldn't find a listing matching %q.", m[1])
		}
		names := make([]string, 0, len(hits))
		for _, h := range hits {
			names = append(names, h.Title)
		}
		return fmt.Sprintf("%q matches %d listings: %s. Add a word or two.", m[1], len(hits), strings.Join(names, "; "))
	}
	l := hits[0]
	if m[3] != "" {
		removed, err := c.Floors.Delete(l.Title)
		switch {
		case err != nil:
			return "I couldn't save that, so nothing changed."
		case !removed:
			return fmt.Sprintf("%s has no floor.", l.Title)
		}
		return fmt.Sprintf("Removed the floor for %s. Offers get the usual \"sticking with $%d\" reply.", l.Title, l.Price)
	}
	floor, _ := strconv.Atoi(m[2])
	if floor <= 0 || floor >= l.Price {
		return fmt.Sprintf("%s is listed at $%d, so the floor has to be below that.", l.Title, l.Price)
	}
	if err := c.Floors.Set(l.Title, floor); err != nil {
		return "I couldn't save that, so nothing changed."
	}
	return fmt.Sprintf("%s: floor $%d (listed at $%d).", l.Title, floor, l.Price)
}

func (c *ControlRoom) listFloors() string {
	floors := c.Floors.All()
	listings, err := ReadListings(c.ListingsPath)
	if err != nil {
		return "I can't read your listings right now."
	}
	var lines []string
	for _, l := range listings {
		if !l.Available {
			continue
		}
		line := fmt.Sprintf("• %s: $%d, no floor", l.Title, l.Price)
		if f, ok := floors[l.Title]; ok {
			line = fmt.Sprintf("• %s: $%d, floor $%d", l.Title, l.Price, f)
		}
		delete(floors, l.Title)
		lines = append(lines, line)
	}
	for title, f := range floors {
		lines = append(lines, fmt.Sprintf("• %s: floor $%d (not listed now)", title, f))
	}
	if len(lines) == 0 {
		return "No available listings right now."
	}
	return strings.Join(lines, "\n")
}

// ControlRoom lets the seller set secret floor prices by chatting with the
// bot in one private, unencrypted Matrix room. Its client may read anything
// but may only post notices to that one room.
type ControlRoom struct {
	RoomID       string
	API          *MatrixAPI
	Floors       *FloorStore
	ListingsPath string
	Owners       map[string]bool
	Log          *slog.Logger
	PollEvery    time.Duration

	seen  map[string]bool
	since int64
	txn   int
}

// NewControlAPI returns a client that can read, and post notices only to room.
func NewControlAPI(homeserver, token, room string) *MatrixAPI {
	api := NewMatrixAPI(homeserver, token, true)
	api.NoticeRoom = room
	return api
}

// Check refuses an encrypted room: replies there would need the bot's own
// Olm device, which the Go port does not have yet.
func (c *ControlRoom) Check() error {
	state, err := c.API.State(c.RoomID)
	if err != nil {
		return fmt.Errorf("reading the control room: %w", err)
	}
	if isEncrypted(state) {
		return fmt.Errorf("the control room %s is encrypted; use an unencrypted room", c.RoomID)
	}
	return nil
}

// Run polls the room forever, answering new commands from the owners.
func (c *ControlRoom) Run() {
	if c.PollEvery == 0 {
		c.PollEvery = 5 * time.Second
	}
	c.seen = map[string]bool{}
	c.since = time.Now().UnixMilli()
	c.Log.Info("Floor price control room ready", "room", c.RoomID, "floors", len(c.Floors.All()))
	for {
		c.Poll()
		time.Sleep(c.PollEvery)
	}
}

// Poll answers every command that arrived since the last poll.
func (c *ControlRoom) Poll() {
	events, _, err := c.API.Messages(c.RoomID, 20, "")
	if err != nil {
		c.Log.Warn("Could not read the control room", "error", err.Error())
		return
	}
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		if c.seen[e.EventID] || e.OriginServerTS < c.since {
			continue
		}
		c.seen[e.EventID] = true
		if e.Type != "m.room.message" || !c.Owners[e.Sender] {
			continue
		}
		t := textFromContent(e, e.Content)
		if t == nil || t.RelatesTo {
			continue // our own answers are m.notice, so they land here too
		}
		answer := c.HandleCommand(t.Body)
		c.Log.Info("Control room command", "event", e.EventID, "answer", answer)
		if err := c.notice(answer); err != nil {
			c.Log.Error("Could not answer in the control room", "error", err.Error())
		}
	}
}

func (c *ControlRoom) notice(body string) error {
	c.txn++
	txn := fmt.Sprintf("floors-%d-%d", time.Now().UnixNano(), c.txn)
	return c.API.Request(http.MethodPut, RoomPath(c.RoomID, "send/m.room.message/"+txn),
		map[string]any{"msgtype": "m.notice", "body": body}, nil)
}
