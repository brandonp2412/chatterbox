package connector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix/types"
	"golang.org/x/net/html"
)

const marketplaceSellerURL = "https://www.facebook.com/marketplace/you/selling"

type marketplaceListing struct {
	PriceNZD  int64 `json:"price_nzd"`
	Available bool  `json:"available"`
}
type marketplaceSnapshot struct {
	FetchedAt int64                         `json:"fetched_at"`
	Listings  map[string]marketplaceListing `json:"listings"`
}

var marketplaceNZD = regexp.MustCompile(`^NZ\$([0-9]+|[0-9]{1,3}(,[0-9]{3})+)(\.00)?$`)

func parseMarketplaceListings(body []byte) (map[string]marketplaceListing, error) {
	var result map[string]marketplaceListing
	var parseErr error
	var visit func(any)
	visit = func(value any) {
		if parseErr != nil {
			return
		}
		switch node := value.(type) {
		case map[string]any:
			if viewer, ok := node["viewer"].(map[string]any); ok {
				if set, ok := viewer["marketplace_listing_sets"].(map[string]any); ok {
					parsed, err := parseMarketplaceSet(set)
					if err != nil {
						parseErr = err
						return
					}
					if result != nil {
						parseErr = errors.New("ambiguous seller listing collection")
						return
					}
					result = parsed
				}
			}
			for _, child := range node {
				visit(child)
			}
		case []any:
			for _, child := range node {
				visit(child)
			}
		}
	}
	z := html.NewTokenizer(bytes.NewReader(body))
	for {
		token := z.Next()
		if token == html.ErrorToken {
			if !errors.Is(z.Err(), io.EOF) {
				return nil, errors.New("invalid seller HTML")
			}
			break
		}
		if token != html.StartTagToken {
			continue
		}
		name, more := z.TagName()
		if string(name) != "script" {
			continue
		}
		isJSON := false
		for more {
			k, v, next := z.TagAttr()
			if string(k) == "type" && string(v) == "application/json" {
				isJSON = true
			}
			more = next
		}
		if !isJSON || z.Next() != html.TextToken {
			continue
		}
		var data any
		if json.Unmarshal(z.Text(), &data) == nil {
			visit(data)
		}
	}
	if parseErr != nil {
		return nil, parseErr
	}
	if result == nil {
		return nil, errors.New("seller listing collection missing")
	}
	return result, nil
}

func parseMarketplaceSet(set map[string]any) (map[string]marketplaceListing, error) {
	edges, ok := set["edges"].([]any)
	empty, emptyOK := set["is_empty"].(bool)
	if !ok || !emptyOK || empty != (len(edges) == 0) {
		return nil, errors.New("invalid seller collection")
	}
	if page, ok := set["page_info"].(map[string]any); ok && page["has_next_page"] == true {
		return nil, errors.New("paginated seller collection not supported")
	}
	result := make(map[string]marketplaceListing, len(edges))
	for _, raw := range edges {
		edge, _ := raw.(map[string]any)
		node, _ := edge["node"].(map[string]any)
		listing, ok := node["first_listing"].(map[string]any)
		if !ok || listing["is_viewer_seller"] != true {
			return nil, errors.New("unverified seller listing")
		}
		title, ok := listing["marketplace_listing_title"].(string)
		if !ok || strings.TrimSpace(title) == "" {
			return nil, errors.New("missing listing title")
		}
		if _, duplicate := result[title]; duplicate {
			return nil, errors.New("ambiguous listing title")
		}
		price, _ := listing["formatted_price"].(map[string]any)
		display, _ := price["text"].(string)
		matches := marketplaceNZD.FindStringSubmatch(display)
		if matches == nil {
			return nil, errors.New("unsupported listing price")
		}
		amount, err := strconv.ParseInt(strings.ReplaceAll(matches[1], ",", ""), 10, 64)
		if err != nil || amount < 0 || amount > 1000000 {
			return nil, errors.New("invalid listing price")
		}
		status, ok := listing["renderable_listing_status"].(string)
		if !ok || status == "" {
			return nil, errors.New("missing listing status")
		}
		available := status == "IN_STOCK" && listing["is_live"] == true && listing["is_on_marketplace"] == true &&
			listing["is_sold"] == false && listing["is_pending"] == false && listing["is_draft"] == false &&
			listing["is_hidden"] == false && listing["listing_is_rejected"] == false
		result[title] = marketplaceListing{PriceNZD: amount, Available: available}
	}
	return result, nil
}

func writeMarketplaceSnapshot(path string, listings map[string]marketplaceListing) error {
	data, err := json.Marshal(marketplaceSnapshot{FetchedAt: time.Now().Unix(), Listings: listings})
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".listings-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err = f.Chmod(0640); err != nil {
		return err
	}
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (m *MetaConnector) marketplaceListingLoop(ctx context.Context) {
	path := os.Getenv("CHATTERBOX_MARKETPLACE_SNAPSHOT")
	mxid := os.Getenv("CHATTERBOX_MARKETPLACE_MXID")
	if path == "" || mxid == "" {
		return
	}
	delay := 10 * time.Second
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		listings, err := m.refreshMarketplaceListings(ctx, mxid)
		if err == nil {
			err = writeMarketplaceSnapshot(path, listings)
		}
		if err != nil {
			m.Bridge.Log.Warn().Err(err).Msg("Chatterbox listing refresh failed; retained previous snapshot")
			delay = time.Minute
		} else {
			m.Bridge.Log.Info().Int("listing_count", len(listings)).Msg("Chatterbox native seller snapshot refreshed")
			delay = 10 * time.Minute
		}
	}
}

func (m *MetaConnector) refreshMarketplaceListings(ctx context.Context, mxid string) (map[string]marketplaceListing, error) {
	var selected *MetaClient
	for _, login := range m.Bridge.GetAllCachedUserLogins() {
		if string(login.UserMXID) != mxid {
			continue
		}
		cli, ok := login.Client.(*MetaClient)
		if !ok {
			continue
		}
		if selected != nil {
			return nil, errors.New("multiple bridge logins for configured seller")
		}
		selected = cli
	}
	if selected == nil || !selected.connectLock.TryLock() {
		return nil, errors.New("seller bridge login not ready")
	}
	defer selected.connectLock.Unlock()
	cli := selected.Client
	if cli == nil || !cli.GetPlatform().IsMessenger() {
		return nil, errors.New("seller Facebook client not ready")
	}
	h := cli.GetHTTP()
	headers := h.BuildHeaders(true, true)
	if headers.Get("Cookie") == "" {
		return nil, errors.New("seller bridge web session unavailable")
	}
	reqCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	resp, body, err := h.MakeRequestOnceNoRedirect(reqCtx, marketplaceSellerURL, "GET", headers, nil, types.NONE)
	if err != nil || resp == nil {
		return nil, errors.New("seller request failed")
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("seller HTTP status %d", resp.StatusCode)
	}
	return parseMarketplaceListings(body)
}
