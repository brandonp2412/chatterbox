package chatterbox

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// testdata/golden.json was produced by running the Python service's own
// functions (see the go/README). These tests hold the Go port to them byte
// for byte.

type golden struct {
	Candidates []struct {
		Cfg       int      `json:"cfg"`
		Price     *int     `json:"price"`
		Available *bool    `json:"available"`
		Keys      []string `json:"keys"`
		Values    []string `json:"values"`
	} `json:"candidates"`
	Glide []struct {
		Cfg    int       `json:"cfg"`
		Price  *int      `json:"price"`
		Policy *[]string `json:"policy"`
		Wire   string    `json:"wire"`
	} `json:"glide"`
	Address []struct {
		Cfg   map[string]string `json:"cfg"`
		Price *int              `json:"price"`
		Text  string            `json:"text"`
	} `json:"address"`
	Handover []struct {
		Price *int   `json:"price"`
		Text  string `json:"text"`
	} `json:"handover"`
	Ping []struct {
		Price   *int   `json:"price"`
		Address *bool  `json:"address"`
		Text    string `json:"text"`
	} `json:"ping"`
	Config []struct {
		Extra   map[string]any     `json:"extra"`
		OK      bool               `json:"ok"`
		Summary map[string]float64 `json:"summary"`
	} `json:"config"`
}

func loadGolden(t *testing.T) *golden {
	raw, err := os.ReadFile("testdata/golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g golden
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	return &g
}

func goldenConfigs(t *testing.T) []*Config {
	mk := func(pickup string, replies [][2]string) *Config {
		c := &Config{PickupLocation: pickup, Replies: NewOMap()}
		for _, r := range replies {
			c.Replies.Set(r[0], r[1])
		}
		return c
	}
	return []*Config{
		nil,
		mk("", nil),
		mk("Hauraki, near Takapuna", nil),
		mk("Testville", [][2]string{{"hold", "Not holding, sorry. {listed}"}, {"condition", "Works {{fine}} at {price}."}, {"greeting", "Kia ora! {pickup}"}}),
		mk("x", [][2]string{{"condition", "It works fine, no problems."}, {"payment", "Cash or bank transfer."}, {"pickup_payment", "Cash on pickup please."}}),
	}
}

func avail(b *bool) Availability {
	switch {
	case b == nil:
		return Unknown
	case *b:
		return Available
	}
	return Unavailable
}

func TestGoldenCandidates(t *testing.T) {
	g := loadGolden(t)
	cfgs := goldenConfigs(t)
	for _, c := range g.Candidates {
		got := ReplyCandidates(c.Price, avail(c.Available), cfgs[c.Cfg])
		var values []string
		for _, k := range got.Keys() {
			v, _ := CandidateText(got, k)
			values = append(values, v)
		}
		if !reflect.DeepEqual(got.Keys(), c.Keys) || !reflect.DeepEqual(values, c.Values) {
			t.Errorf("cfg %d price %v: got %v %q, want %v %q", c.Cfg, c.Price, got.Keys(), values, c.Keys, c.Values)
		}
	}
}

func TestGoldenGlideWire(t *testing.T) {
	g := loadGolden(t)
	cfgs := goldenConfigs(t)
	history := []HistoryItem{
		{Role: "buyer", Text: "Hi \"there\" \\ é 😀\n\ttab\x01\x1f\x7f"},
		{Role: "seller", Text: "Yes, it's available! Are you interested?"},
	}
	for i, c := range g.Glide {
		cfg := cfgs[c.Cfg]
		pickup := ""
		if cfg != nil {
			pickup = cfg.PickupLocation
		}
		var policy []string
		if c.Policy != nil {
			policy = append([]string{}, *c.Policy...)
		}
		candidates := ReplyCandidates(c.Price, Available, cfg)
		payload := GlideRequest("Buyer · SSD 1TB", history, "Is this still available? Ünï 😀", candidates, Available, c.Price, pickup, policy)
		wire, err := PyDumps(payload)
		if err != nil {
			t.Fatal(err)
		}
		if string(wire) != c.Wire {
			t.Errorf("case %d: wire differs\n got: %s\nwant: %s", i, wire, c.Wire)
		}
	}
}

func TestGoldenMessages(t *testing.T) {
	g := loadGolden(t)
	for _, c := range g.Address {
		cfg := &Config{PickupAddress: c.Cfg["pickup_address"], PickupAddressMessage: c.Cfg["pickup_address_message"], PickupLocation: c.Cfg["pickup_location"]}
		if got := MustPickupAddressMessage(cfg, c.Price); got != c.Text {
			t.Errorf("address %v: got %q want %q", c.Cfg, got, c.Text)
		}
	}
	long := ""
	for i := 0; i < 200; i++ {
		long += "Ünï😀"
	}
	long += "end"
	for _, c := range g.Handover {
		if got := HandoverMessage("!r:x", "$e", "Buyer · SSD", c.Price, long, "$"); got != c.Text {
			t.Errorf("handover: got %q want %q", got, c.Text)
		}
	}
	for _, c := range g.Ping {
		result := AddressNotApplicable
		if c.Address != nil {
			result = map[bool]AddressResult{true: AddressSent, false: AddressNotSent}[*c.Address]
		}
		if got := BuyerReadyBody(c.Price, "$", result); got != c.Text {
			t.Errorf("ping: got %q want %q", got, c.Text)
		}
	}
}

func TestGoldenConfig(t *testing.T) {
	g := loadGolden(t)
	dir := t.TempDir()
	for _, c := range g.Config {
		base := map[string]any{"marketplace_space_id": "!a:b", "send_enabled": false, "self_senders": []any{"@x:b"}}
		for k, v := range c.Extra {
			base[k] = v
		}
		raw, _ := json.Marshal(base)
		path := filepath.Join(dir, "c.json")
		_ = os.WriteFile(path, raw, 0o600)
		cfg, err := LoadConfig(path)
		if (err == nil) != c.OK {
			t.Errorf("config %v: err=%v, python ok=%v", c.Extra, err, c.OK)
			continue
		}
		if cfg != nil {
			got := map[string]float64{
				"glide_min_confidence": cfg.GlideMinConfidence, "glide_timeout_seconds": cfg.GlideTimeoutSeconds,
				"handover_min_confidence": cfg.HandoverMinConfidence, "unanswered_alert_seconds": cfg.UnansweredAlertSeconds,
			}
			if !reflect.DeepEqual(got, c.Summary) {
				t.Errorf("config %v: got %v want %v", c.Extra, got, c.Summary)
			}
		}
	}
}
