package connector

import (
	"encoding/json"
	"strings"
	"testing"
)

func fixtureListing(title, status string, sold bool) map[string]any {
	return map[string]any{"is_viewer_seller": true, "marketplace_listing_title": title,
		"formatted_price": map[string]any{"text": "NZ$50"}, "renderable_listing_status": status,
		"is_live": true, "is_on_marketplace": true, "is_sold": sold, "is_pending": false,
		"is_draft": false, "is_hidden": false, "listing_is_rejected": false}
}

func fixtureHTML(items ...map[string]any) []byte {
	edges := []any{}
	for _, item := range items {
		edges = append(edges, map[string]any{"node": map[string]any{"first_listing": item}})
	}
	data, _ := json.Marshal(map[string]any{"viewer": map[string]any{"marketplace_listing_sets": map[string]any{"edges": edges, "is_empty": len(edges) == 0}}})
	return []byte(`<html><script type="application/json">` + string(data) + `</script></html>`)
}

func TestMarketplaceListings(t *testing.T) {
	got, err := parseMarketplaceListings(fixtureHTML(fixtureListing("RAM", "IN_STOCK", false), fixtureListing("SSD", "SOLD", true)))
	if err != nil || len(got) != 2 || !got["RAM"].Available || got["SSD"].Available || got["RAM"].PriceNZD != 50 {
		t.Fatalf("unexpected result: %v %v", got, err)
	}
}

func TestMarketplaceRejectAmbiguous(t *testing.T) {
	item := fixtureListing("RAM", "IN_STOCK", false)
	if _, err := parseMarketplaceListings(fixtureHTML(item, item)); err == nil {
		t.Fatal("accepted duplicate title")
	}
	if _, err := parseMarketplaceListings([]byte("<html>login</html>")); err == nil {
		t.Fatal("accepted login page")
	}
	item["is_viewer_seller"] = false
	if _, err := parseMarketplaceListings(fixtureHTML(item)); err == nil {
		t.Fatal("accepted other seller")
	}
}

func TestMarketplaceMissingFlagsNeverAvailable(t *testing.T) {
	item := fixtureListing("RAM", "IN_STOCK", false)
	delete(item, "is_sold")
	got, err := parseMarketplaceListings(fixtureHTML(item))
	if err != nil || got["RAM"].Available {
		t.Fatal("missing flag treated as available")
	}
	item["formatted_price"] = map[string]any{"text": "US$50"}
	if _, err := parseMarketplaceListings(fixtureHTML(item)); err == nil {
		t.Fatal("accepted wrong currency")
	}
}

func TestMarketplaceEmptyAndPagination(t *testing.T) {
	got, err := parseMarketplaceListings(fixtureHTML())
	if err != nil || len(got) != 0 {
		t.Fatal("failed valid empty collection")
	}
	raw := strings.Replace(string(fixtureHTML(fixtureListing("RAM", "IN_STOCK", false))), `"is_empty":false`, `"is_empty":false,"page_info":{"has_next_page":true}`, 1)
	if _, err := parseMarketplaceListings([]byte(raw)); err == nil {
		t.Fatal("accepted incomplete collection")
	}
}
