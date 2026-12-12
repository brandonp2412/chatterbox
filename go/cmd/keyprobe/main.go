// Command keyprobe reports how many recent Marketplace messages can be
// decrypted from the server key backup alone. It prints counts only, never
// keys, tokens or message text.
package main

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"maunium.net/go/mautrix/crypto/backup"
	"maunium.net/go/mautrix/crypto/goolm/session"
	"maunium.net/go/mautrix/crypto/utils"
)

func readEnv(p string) map[string]string {
	out := map[string]string{}
	f, err := os.Open(p)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if l == "" || strings.HasPrefix(l, "#") || !strings.Contains(l, "=") {
			continue
		}
		k, v, _ := strings.Cut(l, "=")
		out[k] = strings.Trim(strings.TrimSpace(v), `"'`)
	}
	return out
}

var root, token string

func get(path string, v any) (int, error) {
	req, _ := http.NewRequest("GET", strings.TrimRight(root, "/")+"/_matrix/client/v3/"+path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return resp.StatusCode, nil
	}
	return 200, json.NewDecoder(resp.Body).Decode(v)
}

type ev struct {
	Type    string         `json:"type"`
	Sender  string         `json:"sender"`
	EventID string         `json:"event_id"`
	TS      int64          `json:"origin_server_ts"`
	Content map[string]any `json:"content"`
	State   *string        `json:"state_key"`
}

func main() {
	cd := os.Getenv("CREDENTIALS_DIRECTORY")
	env := readEnv(filepath.Join(cd, "marketplace-matrix.env"))
	root, token = env["MATRIX_HOMESERVER_URL"], env["MATRIX_ACCESS_TOKEN"]
	user := env["MATRIX_USER_ID"]
	rk, _ := os.ReadFile(filepath.Join(cd, "marketplace-recovery-key"))
	key, err := backup.MegolmBackupKeyFromBytes(utils.DecodeBase58RecoveryKey(strings.TrimSpace(string(rk))))
	if err != nil {
		panic(err)
	}
	var ver struct {
		Version  string `json:"version"`
		AuthData struct {
			PublicKey string `json:"public_key"`
		} `json:"auth_data"`
	}
	get("room_keys/version", &ver)
	fmt.Println("backup version", ver.Version, "pubkey matches:", ver.AuthData.PublicKey == base64.RawStdEncoding.EncodeToString(key.PublicKey().Bytes()))
	cfgRaw, _ := os.ReadFile(os.ExpandEnv("$HOME/.config/marketplace-replies/config.json"))
	var cfg struct {
		Space   string   `json:"marketplace_space_id"`
		Senders []string `json:"self_senders"`
	}
	json.Unmarshal(cfgRaw, &cfg)
	var spaceState []ev
	get("rooms/"+url.PathEscape(cfg.Space)+"/state", &spaceState)
	self := map[string]bool{}
	for _, s := range cfg.Senders {
		self[s] = true
	}
	type tally struct {
		total, ok, missing, fail int
		newestOK, newestMiss     int64
	}
	stats := map[string]*tally{"buyer": {}, "self_user": {}, "puppet": {}, "other": {}}
	cache := map[string]*session.MegolmInboundSession{}
	rooms := 0
	for _, e := range spaceState {
		if e.Type != "m.space.child" || e.State == nil {
			continue
		}
		room := *e.State
		var batch struct {
			Chunk []ev `json:"chunk"`
		}
		if code, _ := get("rooms/"+url.PathEscape(room)+"/messages?dir=b&limit=30", &batch); code != 200 {
			continue
		}
		rooms++
		for _, m := range batch.Chunk {
			if m.Type != "m.room.encrypted" {
				continue
			}
			cat := "other"
			switch {
			case m.Sender == user:
				cat = "self_user"
			case self[m.Sender]:
				cat = "puppet"
			case strings.HasPrefix(m.Sender, "@facebook_"):
				cat = "buyer"
			}
			t := stats[cat]
			t.total++
			sid, _ := m.Content["session_id"].(string)
			ct, _ := m.Content["ciphertext"].(string)
			s := cache[room+"|"+sid]
			if s == nil {
				var data struct {
					SessionData backup.EncryptedSessionData[backup.MegolmSessionData] `json:"session_data"`
				}
				code, err := get("room_keys/keys/"+url.PathEscape(room)+"/"+url.PathEscape(sid)+"?version="+url.QueryEscape(ver.Version), &data)
				if code == 404 {
					t.missing++
					if m.TS > t.newestMiss {
						t.newestMiss = m.TS
					}
					continue
				}
				if err != nil || code != 200 {
					t.fail++
					continue
				}
				sd, err := data.SessionData.Decrypt(key)
				if err != nil {
					t.fail++
					continue
				}
				s, err = session.NewMegolmInboundSessionFromExport([]byte(sd.SessionKey))
				if err != nil {
					t.fail++
					continue
				}
				cache[room+"|"+sid] = s
			}
			if _, _, err := s.Decrypt([]byte(ct)); err != nil {
				t.fail++
				continue
			}
			t.ok++
			if m.TS > t.newestOK {
				t.newestOK = m.TS
			}
		}
	}
	now := time.Now().UnixMilli()
	fmt.Println("rooms read:", rooms)
	for k, t := range stats {
		fmt.Printf("%s: total=%d ok=%d missing=%d fail=%d newestOK_age_h=%.1f newestMissing_age_h=%.1f\n", k, t.total, t.ok, t.missing, t.fail, float64(now-t.newestOK)/3.6e6, float64(now-t.newestMiss)/3.6e6)
	}
}
