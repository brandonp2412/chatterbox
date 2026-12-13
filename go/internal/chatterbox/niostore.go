package chatterbox

import (
	"bufio"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/crypto/goolm/account"
	gcrypto "maunium.net/go/mautrix/crypto/goolm/crypto"
	"maunium.net/go/mautrix/crypto/goolm/libolmpickle"
	"maunium.net/go/mautrix/crypto/olm"
	"maunium.net/go/mautrix/id"
	_ "modernc.org/sqlite"
)

// NioStore is what the Python service's matrix-nio key store holds that the
// Go service needs to carry on as the same Matrix device.
type NioStore struct {
	UserID    string
	DeviceID  string
	Account   *crypto.OlmAccount
	Sessions  []*crypto.InboundGroupSession
	SyncToken string
	// Skipped counts group sessions that could not be read (old formats).
	Skipped int
}

// nio pickles with vodozemac, keyed by SHA-256 of the passphrase; the cipher
// is the one libolm uses, and the plaintext is JSON.
func nioUnpickle(passphrase string, blob []byte) ([]byte, error) {
	key := sha256.Sum256([]byte(passphrase))
	return libolmpickle.Unpickle(key[:], blob)
}

type vzAccount struct {
	SigningKey struct {
		Normal   *[32]byte `json:"Normal"`
		Expanded *[64]byte `json:"Expanded"`
	} `json:"signing_key"`
	DiffieHellmanKey [32]byte `json:"diffie_hellman_key"`
	OneTimeKeys      struct {
		NextKeyID   uint64              `json:"next_key_id"`
		PublicKeys  map[string][32]byte `json:"public_keys"`
		PrivateKeys map[string][32]byte `json:"private_keys"`
	} `json:"one_time_keys"`
}

type vzInboundGroupSession struct {
	InitialRatchet struct {
		Counter uint32    `json:"counter"`
		Inner   [128]byte `json:"inner"`
	} `json:"initial_ratchet"`
	SigningKey [32]byte `json:"signing_key"`
	Config     struct {
		Version string `json:"version"`
	} `json:"config"`
}

func goolmAccountFromNio(plain []byte) (*account.Account, error) {
	var vz vzAccount
	if err := json.Unmarshal(plain, &vz); err != nil {
		return nil, fmt.Errorf("account pickle: %w", err)
	}
	if vz.SigningKey.Normal == nil {
		return nil, errors.New("account signing key is not a plain Ed25519 seed")
	}
	acc := &account.Account{}
	acc.IdKeys.Ed25519 = gcrypto.Ed25519GenerateFromSeed(vz.SigningKey.Normal[:])
	curve, err := gcrypto.Curve25519GenerateFromPrivate(gcrypto.Curve25519PrivateKey(vz.DiffieHellmanKey[:]))
	if err != nil {
		return nil, err
	}
	acc.IdKeys.Curve25519 = curve
	for idText, priv := range vz.OneTimeKeys.PrivateKeys {
		n, err := strconv.ParseUint(idText, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("one-time key id %q: %w", idText, err)
		}
		pair, err := gcrypto.Curve25519GenerateFromPrivate(gcrypto.Curve25519PrivateKey(priv[:]))
		if err != nil {
			return nil, err
		}
		_, unpublished := vz.OneTimeKeys.PublicKeys[idText]
		acc.OTKeys = append(acc.OTKeys, gcrypto.OneTimeKey{ID: uint32(n), Published: !unpublished, Key: pair})
	}
	if vz.OneTimeKeys.NextKeyID > 1<<31 {
		return nil, errors.New("one-time key counter out of range")
	}
	acc.NextOneTimeKeyID = uint32(vz.OneTimeKeys.NextKeyID)
	return acc, nil
}

// megolmExport builds a v1 session export (version, counter, ratchet,
// signing key), the form every Olm library imports.
func megolmExport(vz *vzInboundGroupSession) []byte {
	buf := make([]byte, 0, 1+4+128+32)
	buf = append(buf, 1)
	buf = binary.BigEndian.AppendUint32(buf, vz.InitialRatchet.Counter)
	buf = append(buf, vz.InitialRatchet.Inner[:]...)
	buf = append(buf, vz.SigningKey[:]...)
	return []byte(base64.RawStdEncoding.EncodeToString(buf))
}

func openSQLiteReadOnly(path string) (*sql.DB, error) {
	return sql.Open("sqlite", sqliteURI(path, "mode=ro&_pragma=busy_timeout(5000)"))
}

// ReadNioStore reads the account, the room keys and the sync position from
// a matrix-nio SQLite store. The caller must check the account's identity
// keys against the device's keys on the homeserver.
func ReadNioStore(path, passphrase string) (*NioStore, error) {
	db, err := openSQLiteReadOnly(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	out := &NioStore{}
	var blob []byte
	var accountID int64
	if err := db.QueryRow(`select id, account, user_id, device_id from accounts`).Scan(&accountID, &blob, &out.UserID, &out.DeviceID); err != nil {
		return nil, fmt.Errorf("nio account: %w", err)
	}
	plain, err := nioUnpickle(passphrase, blob)
	if err != nil {
		return nil, fmt.Errorf("nio account: %w", err)
	}
	acc, err := goolmAccountFromNio(plain)
	if err != nil {
		return nil, err
	}
	ed, curve, err := acc.IdentityKeys()
	if err != nil {
		return nil, err
	}
	published := map[string]string{}
	rows, err := db.Query(`select k.key_type, k.key from keys k join devicekeys d on d.id = k.device_id
		where d.user_id = ? and d.device_id = ? and d.account_id = ?`, out.UserID, out.DeviceID, accountID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var kt, k string
		if err := rows.Scan(&kt, &k); err != nil {
			rows.Close()
			return nil, err
		}
		published[kt] = k
	}
	rows.Close()
	// nio does not always list its own device; the live service checks the
	// keys against the homeserver before using the account either way.
	if len(published) > 0 && (published["ed25519"] != string(ed) || published["curve25519"] != string(curve)) {
		return nil, fmt.Errorf("nio account keys do not match the device's published keys (ed25519 %v, curve25519 %v, %d published)", published["ed25519"] == string(ed), published["curve25519"] == string(curve), len(published))
	}
	out.Account = &crypto.OlmAccount{Internal: acc, Shared: true}
	_ = db.QueryRow(`select token from synctokens where account_id = ?`, accountID).Scan(&out.SyncToken)
	return out, readNioGroupSessions(db, passphrase, accountID, out)
}

func readNioGroupSessions(db *sql.DB, passphrase string, accountID int64, out *NioStore) error {
	rows, err := db.Query(`select session_id, sender_key, fp_key, room_id, session from megolminboundsessions where account_id = ?`, accountID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var sessionID, senderKey, fpKey, roomID string
		var sblob []byte
		if err := rows.Scan(&sessionID, &senderKey, &fpKey, &roomID, &sblob); err != nil {
			return err
		}
		igs, err := nioGroupSession(passphrase, sblob, sessionID, senderKey, fpKey, roomID)
		if err != nil {
			out.Skipped++
			continue
		}
		out.Sessions = append(out.Sessions, igs)
	}
	return rows.Err()
}

func nioGroupSession(passphrase string, blob []byte, sessionID, senderKey, fpKey, roomID string) (*crypto.InboundGroupSession, error) {
	plain, err := nioUnpickle(passphrase, blob)
	if err != nil {
		return nil, err
	}
	var vz vzInboundGroupSession
	if err := json.Unmarshal(plain, &vz); err != nil {
		return nil, err
	}
	if !strings.EqualFold(vz.Config.Version, "V1") {
		return nil, fmt.Errorf("megolm session config %q", vz.Config.Version)
	}
	internal, err := olm.InboundGroupSessionImport(megolmExport(&vz))
	if err != nil {
		return nil, err
	}
	if string(internal.ID()) != sessionID {
		return nil, errors.New("megolm session id mismatch")
	}
	return &crypto.InboundGroupSession{
		Internal: internal, SigningKey: id.Ed25519(fpKey), SenderKey: id.Curve25519(senderKey),
		RoomID: id.RoomID(roomID), KeySource: id.KeySourceImport, ReceivedAt: time.Now().UTC(),
	}, nil
}

// DeviceList is nio's trusted_devices or ignored_devices file: one device
// per line, "user device matrix-ed25519 key". The key is "user|device".
type DeviceList map[string]string

func ReadDeviceList(path string) (DeviceList, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return DeviceList{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := DeviceList{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 4 && fields[2] == "matrix-ed25519" {
			out[fields[0]+"|"+fields[1]] = fields[3]
		}
	}
	return out, sc.Err()
}

// sqliteURI makes a file: URI; only the characters SQLite's URI parser
// treats specially are escaped.
func sqliteURI(path, query string) string {
	return "file:" + strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(path) + "?" + query
}
