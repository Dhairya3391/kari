package flystream

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"kari/internal/config"
	"kari/internal/httpclient"
	"kari/internal/provider"
)

var reAnubisChallenge = regexp.MustCompile(`(?s)<script[^>]+id="anubis_challenge"[^>]*>(.*?)</script>`)

type anubisChallenge struct {
	Challenge struct {
		ID         string `json:"id"`
		RandomData string `json:"randomData"`
		Difficulty int    `json:"difficulty"`
	} `json:"challenge"`
}

func (c *Client) ensureAnubis(ctx context.Context) (string, error) {
	c.anubisMu.Lock()
	if c.anubisCookie != "" && time.Now().Before(c.anubisExpires) {
		v := c.anubisCookie
		c.anubisMu.Unlock()
		return v, nil
	}
	c.anubisMu.Unlock()

	cookie, expires, err := c.solveAnubis(ctx)
	if err != nil {
		return "", err
	}
	c.anubisMu.Lock()
	if cookie != "" {
		c.anubisCookie = cookie
		c.anubisExpires = expires
	}
	v := c.anubisCookie
	c.anubisMu.Unlock()
	return v, nil
}

func (c *Client) ensureSession(ctx context.Context, pageURL string) (string, error) {
	c.anubisMu.Lock()
	if c.sessionCookies != "" && time.Now().Before(c.sessionExpires) {
		v := c.sessionCookies
		c.anubisMu.Unlock()
		return v, nil
	}
	c.anubisMu.Unlock()

	anubis, err := c.ensureAnubis(ctx)
	if err != nil {
		return "", err
	}

	// Visit the title page so the site issues fs_seen2 and session cookies.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pageURL, nil)
	if err != nil {
		return "", fmt.Errorf("flystream session warmup: %w", err)
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("User-Agent", config.DesktopUserAgent)
	if anubis != "" {
		req.Header.Set("Cookie", anubis)
	}
	resp, err := c.http.Do(req)
	if err == nil {
		extra := collectCookies(resp.Header.Values("Set-Cookie"))
		_ = resp.Body.Close()
		anubis = mergeCookies(anubis, extra)
	} else if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	c.anubisMu.Lock()
	c.sessionCookies = anubis
	c.sessionExpires = time.Now().Add(30 * time.Minute)
	c.anubisMu.Unlock()
	return anubis, nil
}

func (c *Client) invalidateSession() {
	c.anubisMu.Lock()
	c.anubisCookie = ""
	c.anubisExpires = time.Time{}
	c.sessionCookies = ""
	c.sessionExpires = time.Time{}
	c.anubisMu.Unlock()
}

func (c *Client) solveAnubis(ctx context.Context) (string, time.Time, error) {
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.siteBase+"/", nil)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("flystream anubis challenge: %w", err)
	}
	req.Header.Set("User-Agent", config.DesktopUserAgent)
	req.Header.Set("Accept", "text/html,*/*")
	resp, err := c.http.Do(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return "", time.Time{}, fmt.Errorf("flystream anubis challenge: %w", err)
	}
	body, err := httpclient.ReadCapped(resp)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("flystream anubis challenge read: %w", err)
	}
	verifyCookie := cookieValue(resp.Header.Values("Set-Cookie"), "techaro.lol-anubis-cookie-verification-")
	if !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") {
		if auth := cookieValue(resp.Header.Values("Set-Cookie"), "techaro.lol-anubis-auth-"); auth != "" {
			return auth, time.Now().Add(30 * time.Minute), nil
		}
		return "", time.Now().Add(30 * time.Minute), nil
	}
	m := reAnubisChallenge.FindSubmatch(body)
	if m == nil {
		if auth := cookieValue(resp.Header.Values("Set-Cookie"), "techaro.lol-anubis-auth-"); auth != "" {
			return auth, time.Now().Add(30 * time.Minute), nil
		}
		return "", time.Now().Add(30 * time.Minute), nil
	}
	var ch anubisChallenge
	if err := json.Unmarshal(m[1], &ch); err != nil {
		return "", time.Time{}, fmt.Errorf("flystream anubis decode: %w", err)
	}
	if ch.Challenge.ID == "" || ch.Challenge.RandomData == "" || ch.Challenge.Difficulty <= 0 || ch.Challenge.Difficulty > 10 {
		return "", time.Time{}, fmt.Errorf("flystream anubis: malformed challenge: %w", provider.ErrUpstreamChanged)
	}
	nonce, hash := solveAnubisFast(ch.Challenge.RandomData, ch.Challenge.Difficulty)
	elapsed := time.Since(start).Milliseconds()
	passURL := c.siteBase + "/.within.website/x/cmd/anubis/api/pass-challenge?" + url.Values{
		"id":          {ch.Challenge.ID},
		"response":    {hash},
		"nonce":       {strconv.Itoa(nonce)},
		"redir":       {c.siteBase + "/"},
		"elapsedTime": {strconv.FormatInt(elapsed, 10)},
	}.Encode()

	passReq, err := http.NewRequestWithContext(ctx, http.MethodGet, passURL, nil)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("flystream anubis pass: %w", err)
	}
	passReq.Header.Set("User-Agent", config.DesktopUserAgent)
	passReq.Header.Set("Accept", "text/html,*/*")
	passReq.Header.Set("Referer", c.siteBase+"/")
	if verifyCookie != "" {
		passReq.Header.Set("Cookie", verifyCookie)
	}
	passResp, err := c.noRedir.Do(passReq)
	if err != nil {
		if passResp != nil && passResp.Body != nil {
			_ = passResp.Body.Close()
		}
		return "", time.Time{}, fmt.Errorf("flystream anubis pass: %w", err)
	}
	_, _ = httpclient.ReadCapped(passResp)

	auth := cookieValue(passResp.Header.Values("Set-Cookie"), "techaro.lol-anubis-auth-")
	if auth == "" {
		return "", time.Time{}, fmt.Errorf("flystream anubis: no auth cookie: %w", provider.ErrBlocked)
	}
	return auth, time.Now().Add(30 * time.Minute), nil
}

func solveAnubisFast(randomData string, difficulty int) (int, string) {
	prefix := strings.Repeat("0", difficulty)
	for nonce := 0; ; nonce++ {
		sum := sha256.Sum256([]byte(randomData + strconv.Itoa(nonce)))
		h := hex.EncodeToString(sum[:])
		if strings.HasPrefix(h, prefix) {
			return nonce, h
		}
	}
}

func cookieValue(setCookies []string, namePrefix string) string {
	for _, sc := range setCookies {
		parts := strings.SplitN(sc, ";", 2)
		kv := strings.TrimSpace(parts[0])
		name, value, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		if strings.HasPrefix(name, namePrefix) && strings.TrimSpace(value) != "" {
			return name + "=" + strings.TrimSpace(value)
		}
	}
	return ""
}

func collectCookies(setCookies []string) string {
	var parts []string
	for _, sc := range setCookies {
		kv := strings.TrimSpace(strings.SplitN(sc, ";", 2)[0])
		if kv == "" || !strings.Contains(kv, "=") {
			continue
		}
		parts = append(parts, kv)
	}
	return strings.Join(parts, "; ")
}

func mergeCookies(base, extra string) string {
	base = strings.TrimSpace(base)
	extra = strings.TrimSpace(extra)
	if base == "" {
		return extra
	}
	if extra == "" {
		return base
	}
	return base + "; " + extra
}
