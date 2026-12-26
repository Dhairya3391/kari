// Package aphrodite implements the signed session gate used by the Aphrodite
// content edge (cdn.hls.lol). The edge rejects unauthenticated lookups; real
// masters require an X-Az-* signed request bound to a session minted by the
// /content/index endpoint.
package aphrodite

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"kari/internal/config"
	"kari/internal/httpclient"
	"kari/internal/provider"
	"kari/internal/timeouts"
)

const (
	// channel is the player channel identifier carried by every gate body.
	channel = "z"
	// channelKeyLabel and sealKeyLabel are the domain-separation prefixes the
	// player uses when deriving the request-signing and session keys.
	channelKeyLabel = "aphrodite.z.v2"
	// channelKeySaltHex is the 32-byte salt the player folds into the channel
	// key. It is extracted from the current player bundle's key derivation.
	channelKeySaltHex = "9ffe87cc9d08c07d06514dda26178f231461ddd11af17847988e5faccfc61cc7"
	sealKeyLabel      = "aphrodite-seal-v2"
	// sessionRefreshBuffer refreshes a session before its declared expiry so
	// an in-flight resolve never races the deadline.
	sessionRefreshBuffer = time.Minute
)

// indexRequest is the POST /content/index body.
type indexRequest struct {
	C  string `json:"c"`
	TS int64  `json:"ts"`
	N  string `json:"n"`
	S  string `json:"s"`
}

// indexResponse is the POST /content/index response: the hex-encoded
// AES-256-GCM envelope carrying the session.
type indexResponse struct {
	D string `json:"d"`
}

// sessionPayload is the plaintext inside the index response envelope.
type sessionPayload struct {
	Exp  int64  `json:"exp"`
	Now  int64  `json:"now"`
	SID  string `json:"sid"`
	SKey string `json:"skey"`
}

// session is one minted content-edge session. It is immutable once created.
type session struct {
	id     string
	key    []byte
	expiry time.Time
}

// Gate mints, caches, and applies Aphrodite content-edge sessions. It is safe
// for concurrent use; concurrent resolves share one session mint.
type Gate struct {
	httpClient *http.Client
	baseURL    string
	referer    string

	mu      sync.Mutex
	current *session
	// offset is the server clock minus the local clock in seconds, learned
	// from the session's now field so signed requests match server time.
	offset int64
}

// NewGate constructs a gate for the Aphrodite content edge at baseURL. referer
// is the site origin sent with every request; the edge rejects content lookups
// without it.
func NewGate(httpClient *http.Client, baseURL, referer string) (*Gate, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	parsed, err := url.Parse(baseURL)
	if httpClient == nil || err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("aphrodite gate requires an HTTP client and valid base URL")
	}
	referer = strings.TrimSpace(referer)
	if referer == "" {
		return nil, fmt.Errorf("aphrodite gate requires a referer")
	}
	return &Gate{
		httpClient: httpClient,
		baseURL:    baseURL,
		referer:    referer,
	}, nil
}

// GetJSON fetches path (for example "/content/movie/27205") with the current
// session's X-Az-* headers and decodes the JSON body into out. It mints a
// session on first use, refreshes it before expiry, and retries once when the
// edge answers 401 (renew:true) with a fresh session.
func (g *Gate) GetJSON(ctx context.Context, path string, out any) error {
	sess, err := g.session(ctx)
	if err != nil {
		return err
	}
	for attempt := 0; ; attempt++ {
		status, body, target, err := g.get(ctx, path, sess)
		if err != nil {
			return err
		}
		if status == http.StatusUnauthorized && attempt == 0 {
			g.invalidate(sess)
			sess, err = g.session(ctx)
			if err != nil {
				return err
			}
			continue
		}
		switch status {
		case http.StatusOK:
			if err := json.Unmarshal(body, out); err != nil {
				return fmt.Errorf("aphrodite decode %s: %w", target, err)
			}
			return nil
		case http.StatusNotFound:
			return provider.ErrNoSources
		default:
			return &provider.HTTPError{Code: status, URL: target}
		}
	}
}

// session returns the cached session, minting a new one when it is missing or
// close to expiry. The mutex serializes mints so concurrent resolves share one
// session round-trip.
func (g *Gate) session(ctx context.Context) (*session, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.current != nil && time.Until(g.current.expiry) > sessionRefreshBuffer {
		return g.current, nil
	}
	mintCtx, cancel := context.WithTimeout(ctx, timeouts.AphroditeGate)
	defer cancel()
	sess, err := g.mint(mintCtx)
	if err != nil {
		return nil, err
	}
	g.current = sess
	return sess, nil
}

// invalidate drops sess from the cache so the next lookup mints a fresh one.
func (g *Gate) invalidate(sess *session) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.current == sess {
		g.current = nil
	}
}

// now returns the current server-aligned Unix time in seconds.
func (g *Gate) now() int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return time.Now().Unix() + g.offset
}

// mint runs one index round: sign the channel request, decrypt the returned
// session envelope, and learn the server clock offset. Callers hold g.mu.
func (g *Gate) mint(ctx context.Context) (*session, error) {
	key, err := channelKey()
	if err != nil {
		return nil, err
	}
	ts := time.Now().Unix() + g.offset
	nonce, err := randomHex(8)
	if err != nil {
		return nil, err
	}
	sig := hex.EncodeToString(hmacSHA256(key, fmt.Sprintf("v2:%s:%d:%s", channel, ts, nonce)))
	var idx indexResponse
	if err := g.postJSON(ctx, "/content/index", indexRequest{
		C:  channel,
		TS: ts,
		N:  nonce,
		S:  sig,
	}, &idx); err != nil {
		return nil, fmt.Errorf("aphrodite index: %w", err)
	}
	sess, now, err := decryptSession(key, ts, nonce, idx.D)
	if err != nil {
		return nil, err
	}
	if now != 0 {
		g.offset = now - time.Now().Unix()
	}
	return sess, nil
}

// get performs one signed content lookup and returns the status, body, and
// full URL. The caller maps the status to a provider error.
func (g *Gate) get(ctx context.Context, path string, sess *session) (int, []byte, string, error) {
	nonce, err := randomHex(8)
	if err != nil {
		return 0, nil, "", err
	}
	ts := g.now()
	tag := hex.EncodeToString(hmacSHA256(sess.key, fmt.Sprintf("v2:%s:%s:%d:%s", sess.id, path, ts, nonce)))
	target := g.baseURL + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, nil, "", fmt.Errorf("aphrodite request: %w", err)
	}
	g.setHeaders(req)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Az-Id", sess.id)
	req.Header.Set("X-Az-Ts", strconv.FormatInt(ts, 10))
	req.Header.Set("X-Az-Nonce", nonce)
	req.Header.Set("X-Az-Tag", tag)

	resp, err := g.httpClient.Do(req)
	if err != nil {
		return 0, nil, "", fmt.Errorf("aphrodite request %s: %w", target, err)
	}
	defer resp.Body.Close()
	body, err := httpclient.ReadCapped(resp)
	if err != nil {
		return 0, nil, "", fmt.Errorf("aphrodite read %s: %w", target, err)
	}
	return resp.StatusCode, body, target, nil
}

// postJSON posts one gate request and decodes a non-nil out body.
func (g *Gate) postJSON(ctx context.Context, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return fmt.Errorf("encode request: %w", err)
	}
	target := g.baseURL + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("request: %w", err)
	}
	g.setHeaders(req)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")

	resp, err := g.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("request %s: %w", target, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &provider.HTTPError{Code: resp.StatusCode, URL: target}
	}
	respBody, err := httpclient.ReadCapped(resp)
	if err != nil {
		return fmt.Errorf("read %s: %w", target, err)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(respBody, out); err != nil {
		return fmt.Errorf("decode %s: %w", target, err)
	}
	return nil
}

// setHeaders applies the browser headers every gate request carries.
func (g *Gate) setHeaders(req *http.Request) {
	req.Header.Set("User-Agent", config.DesktopUserAgent)
	req.Header.Set("Referer", g.referer)
	req.Header.Set("Origin", strings.TrimRight(g.referer, "/"))
}

// channelKey derives the request-signing key from the fixed channel salt.
func channelKey() ([]byte, error) {
	salt, err := hex.DecodeString(channelKeySaltHex)
	if err != nil {
		return nil, fmt.Errorf("aphrodite channel salt: %w", err)
	}
	sum := sha256.Sum256(append([]byte(channelKeyLabel), salt...))
	return sum[:], nil
}

// decryptSession opens the index response envelope with the seal key derived
// from the index timestamp and nonce.
func decryptSession(key []byte, ts int64, n, dHex string) (*session, int64, error) {
	blob, err := hex.DecodeString(dHex)
	if err != nil {
		return nil, 0, fmt.Errorf("aphrodite session: %w", provider.ErrUpstreamChanged)
	}
	seal := hmacSHA256(key, fmt.Sprintf("%s|%d|%s", sealKeyLabel, ts, n))
	block, err := aes.NewCipher(seal)
	if err != nil {
		return nil, 0, fmt.Errorf("aphrodite session cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, 0, fmt.Errorf("aphrodite session cipher: %w", err)
	}
	if len(blob) < gcm.NonceSize()+gcm.Overhead() {
		return nil, 0, fmt.Errorf("aphrodite session: %w", provider.ErrUpstreamChanged)
	}
	plain, err := gcm.Open(nil, blob[:gcm.NonceSize()], blob[gcm.NonceSize():], nil)
	if err != nil {
		return nil, 0, fmt.Errorf("aphrodite session: %w", provider.ErrUpstreamChanged)
	}
	var payload sessionPayload
	if err := json.Unmarshal(plain, &payload); err != nil {
		return nil, 0, fmt.Errorf("aphrodite session decode: %w", provider.ErrUpstreamChanged)
	}
	skey, err := hex.DecodeString(payload.SKey)
	if err != nil || payload.SID == "" || len(skey) == 0 || payload.Exp == 0 {
		return nil, 0, fmt.Errorf("aphrodite session: %w", provider.ErrUpstreamChanged)
	}
	return &session{
		id:     payload.SID,
		key:    skey,
		expiry: time.Unix(payload.Exp, 0),
	}, payload.Now, nil
}

// hmacSHA256 signs msg with key.
func hmacSHA256(key []byte, msg string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(msg))
	return mac.Sum(nil)
}

// randomHex returns n random bytes encoded as hex.
func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("aphrodite random: %w", err)
	}
	return hex.EncodeToString(buf), nil
}
