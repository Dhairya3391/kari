// Package aphrodite implements the proof-of-work session gate and request
// signing used by the Aphrodite content edge (cdn.hls.lol). The edge answers
// unauthenticated lookups with a short stand-in playlist; real masters require
// an X-Az-* signed request bound to a session minted by solving the athenaxo
// challenge.
package aphrodite

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/bits"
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
	channel = "a"
	// keySaltHex is the 32-byte salt the player folds into the channel key.
	keySaltHex = "0dd9010527a93833f155fb9c1f9825e0749fb9d92394341b11fcdb2d1eb4f3a8"
	// channelKeyLabel and sealKeyLabel are the domain-separation prefixes the
	// player uses when deriving the request-signing and session keys.
	channelKeyLabel = "aphrodite.a.v2"
	sealKeyLabel    = "aphrodite-seal-v2"
	// sessionRefreshBuffer refreshes a session before its declared expiry so
	// an in-flight resolve never races the deadline.
	sessionRefreshBuffer = time.Minute
)

// challenge is the POST /content/athenaxo/challenge response.
type challenge struct {
	Diff int    `json:"diff"`
	Exp  int64  `json:"exp"`
	Mode int    `json:"mode"`
	Seed string `json:"seed"`
	Tok  string `json:"tok"`
}

// reportRequest is the POST /content/athenaxo/report body.
type reportRequest struct {
	Mode   int   `json:"mode"`
	Diff   int   `json:"diff"`
	MS     int64 `json:"ms"`
	Solved bool  `json:"solved"`
}

// proof is the JSON object serialized into the index request's t field.
type proof struct {
	Seed  string `json:"seed"`
	Diff  int    `json:"diff"`
	Mode  int    `json:"mode"`
	Exp   int64  `json:"exp"`
	Tok   string `json:"tok"`
	Nonce string `json:"nonce"`
	MS    int64  `json:"ms"`
}

// indexRequest is the POST /content/index body. T is the JSON-encoded proof.
type indexRequest struct {
	C  string `json:"c"`
	TS int64  `json:"ts"`
	N  string `json:"n"`
	S  string `json:"s"`
	T  string `json:"t"`
	E  string `json:"e"`
}

// indexResponse is the POST /content/index response: the hex-encoded
// AES-256-GCM envelope carrying the session.
type indexResponse struct {
	D string `json:"d"`
}

// sessionPayload is the plaintext inside the index response envelope.
type sessionPayload struct {
	Exp  int64  `json:"exp"`
	SID  string `json:"sid"`
	SKey string `json:"skey"`
}

// session is one minted content-edge session. It is immutable once created.
type session struct {
	id     string
	key    []byte
	ts     int64
	expiry time.Time
}

// Gate mints, caches, and applies Aphrodite content-edge sessions. It is safe
// for concurrent use; concurrent resolves share one challenge round-trip.
type Gate struct {
	httpClient *http.Client
	baseURL    string
	referer    string

	mu      sync.Mutex
	current *session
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
// proof-of-work round.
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

// mint runs one full gate round: challenge, proof-of-work, report, index, then
// decrypts the returned session.
func (g *Gate) mint(ctx context.Context) (*session, error) {
	var chal challenge
	if err := g.postJSON(ctx, "/content/athenaxo/challenge", map[string]string{"c": channel}, &chal); err != nil {
		return nil, fmt.Errorf("aphrodite challenge: %w", err)
	}
	if chal.Mode != 0 || chal.Diff < 0 || chal.Diff > 256 || chal.Seed == "" || chal.Tok == "" || chal.Exp == 0 {
		return nil, fmt.Errorf("aphrodite challenge: %w", provider.ErrUpstreamChanged)
	}
	nonce, ms, err := solve(ctx, chal.Seed, chal.Diff)
	if err != nil {
		return nil, fmt.Errorf("aphrodite proof of work: %w", err)
	}
	report := reportRequest{Mode: chal.Mode, Diff: chal.Diff, MS: ms, Solved: true}
	if err := g.postJSON(ctx, "/content/athenaxo/report", report, nil); err != nil {
		return nil, fmt.Errorf("aphrodite report: %w", err)
	}
	key, err := channelKey()
	if err != nil {
		return nil, err
	}
	ts := time.Now().Unix()
	n, err := randomHex(8)
	if err != nil {
		return nil, err
	}
	proofBody, err := json.Marshal(proof{
		Seed:  chal.Seed,
		Diff:  chal.Diff,
		Mode:  chal.Mode,
		Exp:   chal.Exp,
		Tok:   chal.Tok,
		Nonce: strconv.FormatUint(nonce, 10),
		MS:    ms,
	})
	if err != nil {
		return nil, fmt.Errorf("aphrodite proof encode: %w", err)
	}
	sig := hex.EncodeToString(hmacSHA256(key, fmt.Sprintf("v2:%s:%d:%s", channel, ts, n)))
	var idx indexResponse
	if err := g.postJSON(ctx, "/content/index", indexRequest{
		C:  channel,
		TS: ts,
		N:  n,
		S:  sig,
		T:  string(proofBody),
		E:  "",
	}, &idx); err != nil {
		return nil, fmt.Errorf("aphrodite index: %w", err)
	}
	return decryptSession(key, ts, n, idx.D)
}

// get performs one signed content lookup and returns the status, body, and
// full URL. The caller maps the status to a provider error.
func (g *Gate) get(ctx context.Context, path string, sess *session) (int, []byte, string, error) {
	nonce, err := randomHex(8)
	if err != nil {
		return 0, nil, "", err
	}
	tag := hex.EncodeToString(hmacSHA256(sess.key, fmt.Sprintf("v2:%s:%s:%d:%s", sess.id, path, sess.ts, nonce)))
	target := g.baseURL + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, nil, "", fmt.Errorf("aphrodite request: %w", err)
	}
	g.setHeaders(req)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Az-Id", sess.id)
	req.Header.Set("X-Az-Ts", strconv.FormatInt(sess.ts, 10))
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
}

// channelKey derives the request-signing key from the fixed channel salt.
func channelKey() ([]byte, error) {
	salt, err := hex.DecodeString(keySaltHex)
	if err != nil {
		return nil, fmt.Errorf("aphrodite channel salt: %w", err)
	}
	sum := sha256.Sum256(append([]byte(channelKeyLabel), salt...))
	return sum[:], nil
}

// decryptSession opens the index response envelope with the seal key derived
// from the index timestamp and nonce.
func decryptSession(key []byte, ts int64, n, dHex string) (*session, error) {
	blob, err := hex.DecodeString(dHex)
	if err != nil {
		return nil, fmt.Errorf("aphrodite session: %w", provider.ErrUpstreamChanged)
	}
	seal := hmacSHA256(key, fmt.Sprintf("%s|%d|%s", sealKeyLabel, ts, n))
	block, err := aes.NewCipher(seal)
	if err != nil {
		return nil, fmt.Errorf("aphrodite session cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("aphrodite session cipher: %w", err)
	}
	if len(blob) < gcm.NonceSize()+gcm.Overhead() {
		return nil, fmt.Errorf("aphrodite session: %w", provider.ErrUpstreamChanged)
	}
	plain, err := gcm.Open(nil, blob[:gcm.NonceSize()], blob[gcm.NonceSize():], nil)
	if err != nil {
		return nil, fmt.Errorf("aphrodite session: %w", provider.ErrUpstreamChanged)
	}
	var payload sessionPayload
	if err := json.Unmarshal(plain, &payload); err != nil {
		return nil, fmt.Errorf("aphrodite session decode: %w", provider.ErrUpstreamChanged)
	}
	skey, err := hex.DecodeString(payload.SKey)
	if err != nil || payload.SID == "" || len(skey) == 0 || payload.Exp == 0 {
		return nil, fmt.Errorf("aphrodite session: %w", provider.ErrUpstreamChanged)
	}
	return &session{
		id:     payload.SID,
		key:    skey,
		ts:     ts,
		expiry: time.Unix(payload.Exp, 0),
	}, nil
}

// solve finds the first nonce whose SHA-256 over the seed followed by the
// little-endian uint64 nonce has at least diff leading zero bits.
func solve(ctx context.Context, seedHex string, diff int) (uint64, int64, error) {
	seed, err := hex.DecodeString(seedHex)
	if err != nil || len(seed) == 0 || diff < 0 || diff > 256 {
		return 0, 0, provider.ErrUpstreamChanged
	}
	start := time.Now()
	buf := make([]byte, len(seed)+8)
	copy(buf, seed)
	for nonce := uint64(0); ; nonce++ {
		if nonce&0xFFFF == 0 {
			select {
			case <-ctx.Done():
				return 0, 0, ctx.Err()
			default:
			}
		}
		binary.LittleEndian.PutUint64(buf[len(seed):], nonce)
		sum := sha256.Sum256(buf)
		if leadingZeroBits(sum[:]) >= diff {
			return nonce, time.Since(start).Milliseconds(), nil
		}
	}
}

// leadingZeroBits counts the leading zero bits in a digest.
func leadingZeroBits(digest []byte) int {
	count := 0
	for _, b := range digest {
		if b == 0 {
			count += 8
			continue
		}
		count += bits.LeadingZeros8(b)
		break
	}
	return count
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
