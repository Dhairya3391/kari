package flystream

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"kari/internal/config"
	"kari/internal/httpclient"
	"kari/internal/logging"
	"kari/internal/provider"
	"kari/internal/provider/kit"
)

// streamsResponse is FlyStream's /api/streams envelope. Entries stay raw so a
// malformed item is skipped instead of discarding the whole answer. Error
// fields carry the site's JSON refusal when playback is blocked.
type streamsResponse struct {
	Streams []json.RawMessage `json:"streams"`
	Error   string            `json:"error"`
	Reauth  string            `json:"reauth"`
	Notice  string            `json:"notice"`
}

// streamItem is one playable stream in a /api/playback-search answer. The
// site names the row with name (or title) and distinguishes same-quality
// buckets with sourceBucket. tvCastUrl points to the signed HLS session.
type streamItem struct {
	URL          string `json:"url"`
	Quality      string `json:"quality"`
	Name         string `json:"name"`
	Title        string `json:"title"`
	SourceBucket string `json:"sourceBucket"`
	ServerSlot   string `json:"serverSlot"`
	TVCastURL    string `json:"tvCastUrl"`
	PlaybackID   string `json:"playbackId"`
}

// ResolveSource resolves the title's playable streams from FlyStream's JSON
// API.
func (c *Client) ResolveSource(ctx context.Context, mediaID string, episode provider.Episode) ([]provider.MediaSource, error) {
	tmdbID, mediaType, season, epNum, err := parseCoordinates(mediaID, episode)
	if err != nil {
		return nil, err
	}
	title, err := c.base.FetchTitle(ctx, tmdbID, mediaType)
	if err != nil {
		// The API can still match by tmdbId alone, so a metadata miss must
		// not discard a cross-provider resolution.
		logging.Debug("flystream title lookup failed", "tmdb", tmdbID, "mediaType", mediaType, "err", err)
		title = ""
	}
	page := c.siteBase + pagePath(mediaType, tmdbID, season, epNum)
	_, _ = c.ensureSession(ctx, page)

	// Default slot plus server slots A-M (the player exposes these).
	slots := []string{"", "A", "B", "C", "D", "E", "F", "G", "I", "J", "K", "L", "M"}
	var raw []json.RawMessage
	var lastErr error
	for _, slot := range slots {
		payload, err := c.fetchStreams(ctx, tmdbID, mediaType, season, epNum, title, slot)
		if err != nil {
			lastErr = err
			continue
		}
		raw = append(raw, payload.Streams...)
	}

	sources := provider.FilterDirectSources(c.mapStreams(ctx, raw, page))
	if len(sources) == 0 {
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, provider.ErrNoSources
	}
	return sources, nil
}

// parseCoordinates extracts the TMDB id and whether the request is for a TV
// episode from the media handle.
func parseCoordinates(mediaID string, episode provider.Episode) (int, string, int, int, error) {
	tmdbID := episode.TMDBID
	if tmdbID <= 0 {
		var err error
		tmdbID, err = strconv.Atoi(strings.TrimSpace(mediaID))
		if err != nil {
			return 0, "", 0, 0, fmt.Errorf("invalid tmdb media ID: %w", err)
		}
		if tmdbID <= 0 {
			return 0, "", 0, 0, fmt.Errorf("invalid tmdb media ID: %q", mediaID)
		}
	}

	mediaType := provider.MediaTypeMovie
	season, epNum := 1, 1
	if episode.Season > 0 || episode.Episode > 0 {
		mediaType = provider.MediaTypeTV
		if episode.Season > 0 {
			season = episode.Season
		}
		if episode.Episode > 0 {
			epNum = episode.Episode
		}
	}
	return tmdbID, mediaType, season, epNum, nil
}

// viewerID returns the 32-hex-character identifier the API expects per
// viewer session.
func viewerID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate viewer id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

func pagePath(mediaType string, tmdbID, season, epNum int) string {
	if mediaType == provider.MediaTypeTV {
		return fmt.Sprintf("/tv/%d/%d/%d", tmdbID, season, epNum)
	}
	return fmt.Sprintf("/movie/%d", tmdbID)
}

// fetchStreams performs one /api/playback-search lookup and classifies
// upstream blocks and rate limits. It retries once after refreshing the
// Anubis session when the site returns a bot/reauth refusal.
func (c *Client) fetchStreams(ctx context.Context, tmdbID int, mediaType string, season, epNum int, title, slot string) (streamsResponse, error) {
	viewer, err := viewerID()
	if err != nil {
		return streamsResponse{}, err
	}
	params := url.Values{}
	params.Set("type", mediaType)
	params.Set("viewerId", viewer)
	params.Set("title", title)
	params.Set("tmdbId", strconv.Itoa(tmdbID))
	params.Set("fast", "1")
	if slot != "" {
		params.Set("slot", slot)
	}
	if mediaType == provider.MediaTypeTV {
		params.Set("season", strconv.Itoa(season))
		params.Set("episode", strconv.Itoa(epNum))
	}
	endpoint := c.siteBase + "/api/playback-search"
	target := endpoint + "?" + params.Encode()
	page := c.siteBase + pagePath(mediaType, tmdbID, season, epNum)

	payload, blocked, err := c.doFetchStreams(ctx, endpoint, target, page)
	if err == nil {
		return payload, nil
	}
	if !blocked {
		return streamsResponse{}, err
	}
	c.invalidateSession()
	payload, _, err = c.doFetchStreams(ctx, endpoint, target, page)
	return payload, err
}

func (c *Client) doFetchStreams(ctx context.Context, endpoint, target, page string) (streamsResponse, bool, error) {
	cookie, err := c.ensureSession(ctx, page)
	if err != nil {
		// No session cookie is still worth trying; the API may allow it.
		logging.Debug("flystream session warmup failed", "err", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return streamsResponse{}, false, fmt.Errorf("flystream streams request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Referer", page)
	req.Header.Set("User-Agent", config.DesktopUserAgent)
	req.Header.Set("Sec-Fetch-Dest", "empty")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return streamsResponse{}, false, fmt.Errorf("flystream streams: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusForbidden:
			return streamsResponse{}, true, fmt.Errorf("flystream streams: %w", provider.ErrBlocked)
		case http.StatusTooManyRequests:
			return streamsResponse{}, false, fmt.Errorf("flystream streams: %w", provider.ErrRateLimited)
		case http.StatusNotFound:
			return streamsResponse{}, false, provider.ErrNoSources
		default:
			return streamsResponse{}, false, &provider.HTTPError{Code: resp.StatusCode, URL: endpoint}
		}
	}
	body, err := httpclient.ReadCapped(resp)
	if err != nil {
		return streamsResponse{}, false, fmt.Errorf("flystream streams read: %w", err)
	}
	if isChallengeResponse(resp, body) {
		return streamsResponse{}, true, fmt.Errorf("flystream streams: %w", provider.ErrBlocked)
	}
	var payload streamsResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return streamsResponse{}, false, fmt.Errorf("flystream streams decode: %w", err)
	}
	if len(payload.Streams) == 0 && (payload.Error != "" || payload.Reauth != "" || payload.Notice != "") {
		return streamsResponse{}, true, fmt.Errorf("flystream streams: %w", provider.ErrBlocked)
	}
	return payload, false, nil
}

// isChallengeResponse recognizes an Anubis/HTML anti-bot page returned with
// HTTP 200 instead of the JSON API answer.
func isChallengeResponse(resp *http.Response, body []byte) bool {
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") {
		return true
	}
	trimmed := bytes.TrimSpace(body)
	return len(trimmed) > 0 && trimmed[0] == '<'
}

// mapStreams converts raw API items into playable sources, skipping malformed
// entries, non-HTTP URLs, and duplicate URLs.
func (c *Client) mapStreams(ctx context.Context, raw []json.RawMessage, pageURL string) []provider.MediaSource {
	sources := make([]provider.MediaSource, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, entry := range raw {
		var item streamItem
		if err := json.Unmarshal(entry, &item); err != nil {
			continue
		}
		streamURL := resolveStreamURL(c.siteBase, item.URL)
		if streamURL == "" {
			continue
		}
		if signed := c.signStreamURL(ctx, item, pageURL); signed != "" {
			streamURL = signed
		}
		dedupeKey := provider.CanonicalSourceURL(streamURL)
		if _, dup := seen[dedupeKey]; dedupeKey == "" || dup {
			continue
		}
		seen[dedupeKey] = struct{}{}

		quality, height := normalizeQuality(item.Quality)
		sources = append(sources, provider.MediaSource{
			URL:            streamURL,
			Quality:        quality,
			Height:         height,
			Backend:        sourceLabel(item),
			Type:           kit.NormalizeSourceKind(streamURL),
			Referer:        c.siteBase + "/",
			UserAgent:      config.DesktopUserAgent,
			SuppressOrigin: true,
		})
	}
	return sources
}

// signStreamURL returns a signed HLS URL via the tv-session endpoint when
// available. On failure it returns empty so the caller keeps the raw URL.
func (c *Client) signStreamURL(ctx context.Context, item streamItem, pageURL string) string {
	tvCastURL := strings.TrimSpace(item.TVCastURL)
	if tvCastURL == "" && strings.TrimSpace(item.PlaybackID) != "" {
		tvCastURL = "/api/tv-session/" + strings.TrimSpace(item.PlaybackID)
	}
	tvCastURL = resolveStreamURL(c.siteBase, tvCastURL)
	if tvCastURL == "" {
		return ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tvCastURL, strings.NewReader("{}"))
	if err != nil {
		return ""
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Referer", pageURL)
	req.Header.Set("User-Agent", config.DesktopUserAgent)
	req.Header.Set("Sec-Fetch-Dest", "empty")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	cookie, _ := c.ensureSession(ctx, pageURL)
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return ""
	}
	body, err := httpclient.ReadCapped(resp)
	if err != nil {
		return ""
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return ""
	}
	return resolveStreamURL(c.siteBase, out.URL)
}

// sourceLabel surfaces the server slot and name so sources stay
// distinguishable in the source list.
func sourceLabel(item streamItem) string {
	name := kit.Clean(item.Name)
	if name == "" {
		name = kit.Clean(item.Title)
	}
	slot := strings.ToUpper(kit.Clean(item.ServerSlot))
	if slot == "" {
		return name
	}
	prefix := "Server " + slot
	if name == "" {
		return prefix
	}
	return prefix + " · " + name
}

// resolveStreamURL qualifies a relative stream path and rejects anything that
// is not an HTTP(S) URL.
func resolveStreamURL(siteBase, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "/") {
		raw = siteBase + raw
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return raw
}

// normalizeQuality folds the declared quality into Kari's label vocabulary.
// Adaptive rows keep Height zero so ranking does not guess a tier.
func normalizeQuality(raw string) (string, int) {
	quality := strings.TrimSpace(raw)
	if quality == "" || kit.IsAdaptiveQuality(quality) {
		return "Auto", 0
	}
	height, label := kit.NormalizeQuality(quality)
	if height <= 0 {
		return "Auto", 0
	}
	return label, height
}
