package moviebox

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"kari/internal/config"
	"kari/internal/httpclient"
	"kari/internal/logging"
	"kari/internal/provider"
)

// MovieBox mobile BFF endpoints. Every path lives under wefeed-mobile-bff and
// is signed with the gateway secret.
const (
	endpointSearch       = "/wefeed-mobile-bff/subject-api/search/v2"
	endpointSeasonInfo   = "/wefeed-mobile-bff/subject-api/season-info"
	endpointPlayInfoV2   = "/wefeed-mobile-bff/subject-api/play-info/v2"
	endpointPlayInfo     = "/wefeed-mobile-bff/subject-api/play-info"
	endpointResourceV2   = "/wefeed-mobile-bff/subject-api/resource/v2"
	endpointExtCaptions  = "/wefeed-mobile-bff/subject-api/get-ext-captions"
	endpointVisitorLogin = "/wefeed-mobile-bff/user-api/visitor-login"
)

// visitorLoginResponse is the guest-token payload returned by visitor-login.
type visitorLoginResponse struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Msg     string `json:"msg"`
	Data    struct {
		Token  string `json:"token"`
		UserID string `json:"userId"`
	} `json:"data"`
}

// getJSON issues a signed GET request and returns the raw response body.
func (c *Client) getJSON(ctx context.Context, endpoint string, params map[string]string, extra map[string]string) ([]byte, error) {
	return c.doAPI(ctx, http.MethodGet, endpoint, params, nil, extra)
}

// postJSON marshals payload and issues a signed POST request.
func (c *Client) postJSON(ctx context.Context, endpoint string, params map[string]string, payload any, extra map[string]string) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}
	return c.doAPI(ctx, http.MethodPost, endpoint, params, body, extra)
}

// decodeJSON unmarshals a response body with a wrapped error.
func decodeJSON(body []byte, target any) error {
	if err := json.Unmarshal(body, target); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

// doAPI ensures a guest token exists, sends the request, and refreshes the
// token once on 401/403.
func (c *Client) doAPI(ctx context.Context, method, endpoint string, params map[string]string, body []byte, extra map[string]string) ([]byte, error) {
	if endpoint != endpointVisitorLogin && c.currentToken() == "" {
		if err := c.refreshToken(ctx); err != nil {
			logging.Debug("moviebox guest login failed", "err", err)
		}
	}
	respBody, err := c.send(ctx, method, endpoint, params, body, extra)
	if err == nil || endpoint == endpointVisitorLogin {
		return respBody, err
	}
	var httpErr *provider.HTTPError
	if errors.As(err, &httpErr) &&
		(httpErr.Code == http.StatusUnauthorized || httpErr.Code == http.StatusForbidden) {
		if refreshErr := c.refreshToken(ctx); refreshErr == nil {
			return c.send(ctx, method, endpoint, params, body, extra)
		}
	}
	return respBody, err
}

// send tries each configured API host until one answers.
func (c *Client) send(ctx context.Context, method, endpoint string, params map[string]string, body []byte, extra map[string]string) ([]byte, error) {
	var lastErr error
	for _, host := range c.hosts {
		data, err := c.sendHost(ctx, host, method, endpoint, params, body, extra)
		if err == nil {
			return data, nil
		}
		lastErr = err
		var httpErr *provider.HTTPError
		if errors.As(err, &httpErr) &&
			httpErr.Code >= 400 && httpErr.Code < 500 && httpErr.Code != http.StatusTooManyRequests {
			return nil, err
		}
	}
	if lastErr != nil {
		return nil, fmt.Errorf("moviebox request %s: %w", endpoint, lastErr)
	}
	return nil, provider.ErrNoSources
}

// sendHost signs and executes one request against a single host.
func (c *Client) sendHost(ctx context.Context, host, method, endpoint string, params map[string]string, body []byte, extra map[string]string) ([]byte, error) {
	parsed, err := url.Parse(host)
	if err != nil || parsed.Host == "" {
		return nil, fmt.Errorf("invalid host %q", host)
	}
	queryParams := make(map[string]string, len(params)+1)
	for key, value := range params {
		queryParams[key] = value
	}
	if _, ok := queryParams["host"]; !ok {
		queryParams["host"] = parsed.Host
	}
	keys := make([]string, 0, len(queryParams))
	for key := range queryParams {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, key+"="+queryParams[key])
	}
	rawQuery := strings.Join(parts, "&")
	pathWithQuery := endpoint
	if rawQuery != "" {
		pathWithQuery += "?" + rawQuery
	}

	ts := time.Now().UnixMilli()
	bodyMD5 := ""
	contentLength := ""
	if len(body) > 0 {
		sum := md5.Sum(body)
		bodyMD5 = hex.EncodeToString(sum[:])
		contentLength = strconv.Itoa(len(body))
	}
	signature, err := signRequest(method, pathWithQuery, bodyMD5, contentLength, ts)
	if err != nil {
		return nil, err
	}
	headers, err := c.requestHeaders(host, ts, extra)
	if err != nil {
		return nil, err
	}
	headers["x-tr-signature"] = signature

	requestURL := host + endpoint
	if rawQuery != "" {
		encoded := url.Values{}
		for key, value := range queryParams {
			encoded.Set(key, value)
		}
		requestURL += "?" + encoded.Encode()
	}
	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, requestURL, reader)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if user := resp.Header.Get("x-user"); user != "" {
		c.adoptUserToken(user)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &provider.HTTPError{Code: resp.StatusCode, URL: requestURL}
	}
	return httpclient.ReadCapped(resp)
}

// requestHeaders builds the signed app header set for a request.
func (c *Client) requestHeaders(baseURL string, ts int64, extra map[string]string) (map[string]string, error) {
	buildTag, err := generateBuildTag(ts)
	if err != nil {
		return nil, err
	}
	info := c.info
	info.BuildTag = buildTag
	infoJSON, err := json.Marshal(info)
	if err != nil {
		return nil, fmt.Errorf("encode client info: %w", err)
	}
	headers := map[string]string{
		"User-Agent":      info.userAgent(),
		"Accept":          "application/json",
		"Content-Type":    "application/json;charset=UTF-8",
		"X-M-Version":     info.VersionName,
		"Referer":         baseURL + "/",
		"X-Sign-Version":  "2.0",
		"X-Client-Token":  generateClientToken(ts),
		"X-Client-Build":  buildTag,
		"X-Client-Info":   string(infoJSON),
		"X-Play-Mode":     "2",
		"X-Forwarded-For": c.forwardedIP,
		"appid":           config.MovieBoxAppID,
		"region":          "IN",
		"lang":            "en",
		"os":              "android",
		"X-Timestamp":     strconv.FormatInt(ts, 10),
	}
	if token := c.currentToken(); token != "" {
		headers["Authorization"] = "Bearer " + token
		headers["X-Client-Status"] = "0"
	} else {
		headers["X-Client-Status"] = "1"
	}
	for key, value := range extra {
		headers[key] = value
	}
	return headers, nil
}

// userAgent renders the Cronet-style UA matching the client info profile.
func (info clientInfo) userAgent() string {
	return fmt.Sprintf(
		"com.community.oneroom/%d (Linux; U; Android %s; en_US; %s; Build/%s; Cronet/135.0.7012.3)",
		info.VersionCode, info.OSVersion, info.Model, info.buildID,
	)
}

// generateClientToken produces the anonymous "<millis>,<md5(reversed)>" token.
func generateClientToken(ts int64) string {
	raw := strconv.FormatInt(ts, 10)
	reversed := reverseString(raw)
	return raw + "," + md5Hex(reversed)
}

// reverseString flips a string's byte order for the client-token MD5 input.
func reverseString(s string) string {
	bytes := []byte(s)
	for i, j := 0, len(bytes)-1; i < j; i, j = i+1, j-1 {
		bytes[i], bytes[j] = bytes[j], bytes[i]
	}
	return string(bytes)
}

// generateBuildTag builds the X-Client-Build stamp for a timestamp.
func generateBuildTag(ts int64) (string, error) {
	randPart, err := randomInt(1000)
	if err != nil {
		return "", err
	}
	stamp := fmt.Sprintf("%d%03d000%d", ts/1000, ts%1000, randPart)
	tag := md5Hex(config.MovieBoxCertSHA256 + config.MovieBoxBuildSalt + stamp)
	return stamp + "." + tag, nil
}

// md5Hex returns the lowercase hex MD5 digest of s.
func md5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// signRequest computes the gateway x-tr-signature value.
func signRequest(method, pathWithQuery, bodyMD5, contentLength string, ts int64) (string, error) {
	key, err := base64.StdEncoding.DecodeString(config.MovieBoxGatewaySecret)
	if err != nil {
		return "", fmt.Errorf("decode gateway secret: %w", err)
	}
	canonical := strings.Join([]string{
		strings.ToUpper(method),
		"application/json",
		"application/json;charset=UTF-8",
		contentLength,
		strconv.FormatInt(ts, 10),
		bodyMD5,
		pathWithQuery,
	}, "\n")
	mac := hmac.New(md5.New, key)
	mac.Write([]byte(canonical))
	signature := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	return fmt.Sprintf("%d|2|%s", ts, signature), nil
}

// refreshToken asks visitor-login for a fresh guest token.
func (c *Client) refreshToken(ctx context.Context) error {
	body, err := c.send(ctx, http.MethodPost, endpointVisitorLogin, nil, []byte("{}"), nil)
	if err != nil {
		return err
	}
	var payload visitorLoginResponse
	if err := decodeJSON(body, &payload); err != nil {
		return err
	}
	if payload.Code != 0 || payload.Data.Token == "" {
		return fmt.Errorf("visitor login code %d: %s", payload.Code, upstreamMessage(payload.Message, payload.Msg))
	}
	c.mu.Lock()
	c.token = payload.Data.Token
	c.mu.Unlock()
	return nil
}

// currentToken returns the cached guest token.
func (c *Client) currentToken() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.token
}

// adoptUserToken stores a refreshed token returned in the x-user header.
func (c *Client) adoptUserToken(raw string) {
	var user struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(raw), &user); err != nil || user.Token == "" {
		return
	}
	c.mu.Lock()
	c.token = user.Token
	c.mu.Unlock()
}
