package chatterbox

import (
	"fmt"
	"unicode"
)

// StateEvent is one room state event as returned by /state.
type StateEvent struct {
	Type     string         `json:"type"`
	StateKey *string        `json:"state_key"`
	Sender   string         `json:"sender"`
	Content  map[string]any `json:"content"`
}

func mapOf(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func pyStr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	default:
		return fmt.Sprint(x)
	}
}

// pyIsDigit mirrors str.isdigit for non-empty strings.
func pyIsDigit(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func isFacebookBridge(content map[string]any) bool {
	return mapOf(content["protocol"])["id"] == "facebookgo" && pyIsDigit(pyStr(defaultTo(mapOf(content["channel"]), "id", "")))
}

func defaultTo(m map[string]any, key string, def any) any {
	if v, ok := m[key]; ok {
		return v
	}
	return def
}

// ClassifyMarketplaceRoom mirrors classify_marketplace_room.
func ClassifyMarketplaceRoom(spaceID string, roomState []StateEvent, children map[string]bool, roomID string) bool {
	if !children[roomID] {
		return false
	}
	hasParent := false
	bridged := false
	for _, e := range roomState {
		if e.Type == "m.space.parent" && e.StateKey != nil && *e.StateKey == spaceID {
			hasParent = true
		}
		if e.Type == "m.bridge" && isFacebookBridge(e.Content) {
			bridged = true
		}
	}
	return hasParent && bridged
}

// BridgeListingName uses the bridge's own conversation metadata.
func BridgeListingName(roomState []StateEvent) string {
	names := map[string]bool{}
	allStrings := true
	for _, e := range roomState {
		if e.Type == "m.bridge" && isFacebookBridge(e.Content) {
			name := defaultTo(mapOf(e.Content["channel"]), "displayname", "")
			s, ok := name.(string)
			if !ok {
				allStrings = false
				s = fmt.Sprintf("%T:%v", name, name)
			}
			names[s] = true
		}
	}
	if len(names) != 1 || !allStrings {
		return ""
	}
	for s := range names {
		return s
	}
	return ""
}

// HandoverMessage mirrors handover_message.
func HandoverMessage(room, eventID, listing string, price *int, message, currency string) string {
	amount := "asking price not verified"
	if price != nil {
		amount = fmt.Sprintf("%s%d", currency, *price)
	}
	return fmt.Sprintf("Marketplace · Buyer ready\n%s\n%s\nBuyer: %s\nhttps://matrix.to/#/%s/%s",
		listing, amount, pyPrefix(message, 600), room, eventID)
}
