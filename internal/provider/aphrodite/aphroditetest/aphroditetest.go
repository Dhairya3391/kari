// Package aphroditetest serves the Aphrodite gate protocol for offline
// provider tests. It answers the index endpoint, verifies the X-Az-* headers on
// content requests, and forwards every other request to the wrapped handler.
package aphroditetest

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	channel   = "z"
	keyLabel  = "aphrodite.z.v2"
	saltHex   = "9ffe87cc9d08c07d06514dda26178f231461ddd11af17847988e5faccfc61cc7"
	sealLabel = "aphrodite-seal-v2"
)

// Gate is an HTTP handler that serves the Aphrodite gate protocol around a
// provider's test handler.
type Gate struct {
	t    *testing.T
	next http.Handler
	key  []byte

	mu        sync.Mutex
	sid       string
	skey      []byte
	mints     int
	renewOnce bool
}

// New constructs a Gate that forwards non-gate requests to next.
func New(t *testing.T, next http.Handler) *Gate {
	t.Helper()
	salt, err := hex.DecodeString(saltHex)
	if err != nil {
		t.Fatalf("aphroditetest: decode salt: %v", err)
	}
	sum := sha256.Sum256(append([]byte(keyLabel), salt...))
	if next == nil {
		next = http.NotFoundHandler()
	}
	return &Gate{t: t, next: next, key: sum[:]}
}

// RenewNext makes the next content request answer 401 renew:true once.
func (g *Gate) RenewNext() {
	g.mu.Lock()
	g.renewOnce = true
	g.mu.Unlock()
}

// Mints reports how many sessions the gate has issued.
func (g *Gate) Mints() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.mints
}

// ServeHTTP answers the gate endpoint, verifies signed content requests, and
// forwards everything else to the wrapped handler.
func (g *Gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/content/index":
		g.index(w, r)
	default:
		if strings.HasPrefix(r.URL.Path, "/content/") && !g.authorize(w, r) {
			return
		}
		g.next.ServeHTTP(w, r)
	}
}

func (g *Gate) index(w http.ResponseWriter, r *http.Request) {
	var body struct {
		C  string `json:"c"`
		TS int64  `json:"ts"`
		N  string `json:"n"`
		S  string `json:"s"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		g.t.Errorf("aphroditetest: decode index: %v", err)
		http.Error(w, "bad index", http.StatusBadRequest)
		return
	}
	wantSig := hex.EncodeToString(hmacSHA256(g.key, fmt.Sprintf("v2:%s:%d:%s", channel, body.TS, body.N)))
	if body.C != channel || body.S != wantSig || len(body.N) != 16 || body.TS == 0 {
		g.t.Errorf("aphroditetest: bad index signature: c=%q ts=%d n=%q s=%q want=%q", body.C, body.TS, body.N, body.S, wantSig)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	sid := randomHex(g.t, 16)
	skey := randomHex(g.t, 32)
	now := time.Now().Unix()
	payload, err := json.Marshal(map[string]any{
		"exp":  now + 1800,
		"now":  now,
		"sid":  sid,
		"skey": skey,
	})
	if err != nil {
		g.t.Errorf("aphroditetest: encode session: %v", err)
		http.Error(w, "encode session", http.StatusInternalServerError)
		return
	}
	seal := hmacSHA256(g.key, fmt.Sprintf("%s|%d|%s", sealLabel, body.TS, body.N))
	block, err := aes.NewCipher(seal)
	if err != nil {
		g.t.Errorf("aphroditetest: session cipher: %v", err)
		http.Error(w, "session cipher", http.StatusInternalServerError)
		return
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		g.t.Errorf("aphroditetest: session gcm: %v", err)
		http.Error(w, "session gcm", http.StatusInternalServerError)
		return
	}
	iv := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(iv); err != nil {
		g.t.Errorf("aphroditetest: session iv: %v", err)
		http.Error(w, "session iv", http.StatusInternalServerError)
		return
	}
	blob := make([]byte, 0, len(iv)+len(payload)+gcm.Overhead())
	blob = append(blob, iv...)
	blob = gcm.Seal(blob, iv, payload, nil)

	skeyBytes, err := hex.DecodeString(skey)
	if err != nil {
		g.t.Errorf("aphroditetest: decode skey: %v", err)
		http.Error(w, "decode skey", http.StatusInternalServerError)
		return
	}
	g.mu.Lock()
	g.sid = sid
	g.skey = skeyBytes
	g.mints++
	g.mu.Unlock()
	writeJSON(w, map[string]string{"d": hex.EncodeToString(blob)})
}

func (g *Gate) authorize(w http.ResponseWriter, r *http.Request) bool {
	g.mu.Lock()
	renew := g.renewOnce
	g.renewOnce = false
	sid := g.sid
	skey := append([]byte(nil), g.skey...)
	g.mu.Unlock()
	if renew {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"renew":true}`))
		return false
	}
	if r.Header.Get("Referer") == "" {
		g.t.Errorf("aphroditetest: %s missing Referer", r.URL.Path)
		http.Error(w, "missing referer", http.StatusForbidden)
		return false
	}
	id := r.Header.Get("X-Az-Id")
	tsHeader := r.Header.Get("X-Az-Ts")
	nonce := r.Header.Get("X-Az-Nonce")
	tag := r.Header.Get("X-Az-Tag")
	if sid == "" || id != sid || tsHeader == "" || len(nonce) != 16 {
		g.t.Errorf("aphroditetest: %s bad session headers: id=%q ts=%q nonce=%q", r.URL.Path, id, tsHeader, nonce)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"renew":true}`))
		return false
	}
	wantTag := hex.EncodeToString(hmacSHA256(skey, fmt.Sprintf("v2:%s:%s:%s:%s", sid, r.URL.Path, tsHeader, nonce)))
	if tag != wantTag {
		g.t.Errorf("aphroditetest: %s bad tag: got=%q want=%q", r.URL.Path, tag, wantTag)
		http.Error(w, "bad tag", http.StatusForbidden)
		return false
	}
	return true
}

func hmacSHA256(key []byte, msg string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(msg))
	return mac.Sum(nil)
}

func randomHex(t *testing.T, n int) string {
	t.Helper()
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		t.Errorf("aphroditetest: random: %v", err)
		return ""
	}
	return hex.EncodeToString(buf)
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}
