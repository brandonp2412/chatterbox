package chatterbox

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"time"
)

// DefaultListingsPath is where the patched bridge writes the seller's listings.
func DefaultListingsPath() string {
	if p := os.Getenv("CHATTERBOX_LISTINGS_PATH"); p != "" {
		return p
	}
	return "/var/lib/chatterbox-listings/listings.json"
}

// ListingInfo uses only a fresh, exact-title snapshot of the seller's own
// listings. room name is "Buyer · Title".
func ListingInfo(roomName, path string, now time.Time) (*int, Availability) {
	_, title, found := strings.Cut(roomName, " · ")
	if !found {
		return nil, Unknown
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, Unknown
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var data map[string]any
	if dec.Decode(&data) != nil {
		return nil, Unknown
	}
	fetched, ok := pyNumber(data["fetched_at"])
	if _, isBool := data["fetched_at"].(bool); !ok || isBool {
		return nil, Unknown
	}
	age := float64(now.UnixNano())/1e9 - fetched
	if !(age >= 0 && age <= ListingMaxAgeSeconds) {
		return nil, Unknown
	}
	listings, ok := data["listings"].(map[string]any)
	if !ok {
		return nil, Unknown
	}
	item, ok := listings[title].(map[string]any)
	if !ok {
		return nil, Unknown
	}
	price, ok := pyInt(item["price_nzd"])
	if !ok || price < 0 || price > 1_000_000 {
		return nil, Unknown
	}
	available, ok := item["available"].(bool)
	if !ok {
		return nil, Unknown
	}
	p := int(price)
	if available {
		return &p, Available
	}
	return &p, Unavailable
}
