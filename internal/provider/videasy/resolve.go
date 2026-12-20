package videasy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"kari/internal/config"
	"kari/internal/logging"
	"kari/internal/provider"
	"kari/internal/provider/kit"
	"kari/internal/timeouts"
)

const (
	// maxSourcesBytes caps one lane-listing response.
	maxSourcesBytes = 1 << 20
	// maxLaneBytes caps one lane's stream listing.
	maxLaneBytes = 1 << 20
)

// sourcesListing is GET /sources: every lane the API currently advertises.
// The response also carries an "n" notice field the player ignores; it is
// deliberately unmapped.
type sourcesListing struct {
	Sources []struct {
		Name  string `json:"name"`
		Group string `json:"group"`
	} `json:"sources"`
}

// laneResponse is GET /sources/{name}: the streams one lane offers.
type laneResponse struct {
	Streams []laneStream `json:"streams"`
}

// laneStream is one playable stream a lane offers. Kind is the container
// vocabulary ("hls"/"mp4"); Label is the declared quality when present.
type laneStream struct {
	Kind  string `json:"kind"`
	URL   string `json:"url"`
	Label string `json:"label"`
	Codec string `json:"codec"`
}

// laneResult is one lane's answer. A nil-stream result with a nil error
// means the lane simply has nothing for this title.
type laneResult struct {
	name    string
	streams []laneStream
	err     error
}

// resolveSources fans out over every advertised lane and collects the
// directly playable streams, keeping lane order stable.
func (c *Client) resolveSources(ctx context.Context, tmdbID int, mediaType string, season, epNum int) ([]provider.MediaSource, error) {
	names, err := c.sourceNames(ctx)
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, provider.ErrNoSources
	}

	results := make([]laneResult, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			results[i] = c.fetchLane(ctx, name, tmdbID, mediaType, season, epNum)
		}(i, name)
	}
	wg.Wait()

	referer := c.playerReferer(mediaType, tmdbID, season, epNum)
	var sources []provider.MediaSource
	var firstErr error
	for _, result := range results {
		if result.err != nil && firstErr == nil {
			firstErr = result.err
		}
		for _, stream := range result.streams {
			if source, ok := mediaSourceFor(result.name, stream, referer); ok {
				sources = append(sources, source)
			}
		}
	}
	sources = provider.FilterDirectSources(kit.DedupeSources(sources))
	if len(sources) == 0 {
		if firstErr != nil {
			return nil, firstErr
		}
		return nil, provider.ErrNoSources
	}
	logging.Debug("resolve done", "provider", c.Name(), "tmdbID", tmdbID, "sources", len(sources))
	return sources, nil
}

// sourceNames lists the lanes the sources API advertises.
func (c *Client) sourceNames(ctx context.Context) ([]string, error) {
	body, err := c.getCap(ctx, c.apiBase+"/sources", maxSourcesBytes)
	if err != nil {
		return nil, fmt.Errorf("videasy sources: %w", err)
	}
	var listing sourcesListing
	if err := json.Unmarshal(body, &listing); err != nil {
		return nil, fmt.Errorf("videasy sources decode: %w", err)
	}
	names := make([]string, 0, len(listing.Sources))
	for _, s := range listing.Sources {
		if name := strings.TrimSpace(s.Name); name != "" {
			names = append(names, name)
		}
	}
	return names, nil
}

// fetchLane asks one lane for the requested title's streams. A missing
// stream set is a valid answer, not an error.
func (c *Client) fetchLane(ctx context.Context, name string, tmdbID int, mediaType string, season, epNum int) laneResult {
	laneCtx, cancel := context.WithTimeout(ctx, timeouts.VideasyLane)
	defer cancel()

	params := url.Values{}
	params.Set("tmdb", strconv.Itoa(tmdbID))
	params.Set("type", mediaType)
	if mediaType == provider.MediaTypeTV {
		params.Set("season", strconv.Itoa(season))
		params.Set("episode", strconv.Itoa(epNum))
	}
	target := c.apiBase + "/sources/" + url.PathEscape(name) + "?" + params.Encode()
	body, err := c.getCap(laneCtx, target, maxLaneBytes)
	if err != nil {
		return laneResult{name: name, err: err}
	}
	var payload laneResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return laneResult{name: name, err: fmt.Errorf("videasy lane %s decode: %w", name, err)}
	}
	return laneResult{name: name, streams: payload.Streams}
}

// mediaSourceFor converts one lane stream into a playable media source.
// Non-HLS/MP4 kinds are skipped; mpv plays HEVC lanes natively, so no codec
// filtering applies.
func mediaSourceFor(lane string, stream laneStream, referer string) (provider.MediaSource, bool) {
	rawURL := strings.TrimSpace(stream.URL)
	if rawURL == "" {
		return provider.MediaSource{}, false
	}
	kind := strings.ToLower(strings.TrimSpace(stream.Kind))
	if kind != provider.SourceTypeHLS && kind != provider.SourceTypeM3U8 && kind != provider.SourceTypeMP4 {
		return provider.MediaSource{}, false
	}
	sourceType := kit.NormalizeSourceKind(kind)
	if sourceType != provider.SourceTypeHLS && sourceType != provider.SourceTypeMP4 {
		sourceType = kit.NormalizeSourceKind(rawURL)
	}
	quality := strings.TrimSpace(stream.Label)
	height := 0
	if quality == "" || kit.IsAdaptiveQuality(quality) {
		quality = "Auto"
	} else {
		height = kit.QualityHeight(quality)
	}
	return provider.MediaSource{
		URL:       rawURL,
		Quality:   quality,
		Height:    height,
		Backend:   laneBackend(lane),
		Type:      sourceType,
		Referer:   referer,
		UserAgent: config.DesktopUserAgent,
	}, true
}

// laneBackend renders a lane name the way the player labels it: the name
// with its first letter uppercased.
func laneBackend(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	return strings.ToUpper(name[:1]) + name[1:]
}

// playerReferer mirrors the embed document URL for this title.
func (c *Client) playerReferer(mediaType string, tmdbID, season, epNum int) string {
	if mediaType == provider.MediaTypeTV {
		return fmt.Sprintf("%s/tv/%d/%d/%d", c.playerBase, tmdbID, season, epNum)
	}
	return fmt.Sprintf("%s/movie/%d", c.playerBase, tmdbID)
}

// getCap performs one cap-gated GET, minting a fresh pass and retrying once
// when the API rejects the cached one with 401/403.
func (c *Client) getCap(ctx context.Context, target string, maxBytes int64) ([]byte, error) {
	body, status, err := c.doCapGet(ctx, target, maxBytes)
	if err != nil {
		return nil, err
	}
	if status == http.StatusOK {
		return body, nil
	}
	if status != http.StatusUnauthorized && status != http.StatusForbidden {
		if status == http.StatusNotFound {
			return nil, provider.ErrNotFound
		}
		return nil, &provider.HTTPError{Code: status, URL: target}
	}
	c.invalidatePass()
	body, status, err = c.doCapGet(ctx, target, maxBytes)
	if err != nil {
		return nil, err
	}
	if status == http.StatusOK {
		return body, nil
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return nil, provider.Wrap(c.Name(), "sources", provider.KindBlocked, &provider.HTTPError{Code: status, URL: target})
	}
	if status == http.StatusNotFound {
		return nil, provider.ErrNotFound
	}
	return nil, &provider.HTTPError{Code: status, URL: target}
}

func (c *Client) doCapGet(ctx context.Context, target string, maxBytes int64) ([]byte, int, error) {
	pass, err := c.ensurePass(ctx)
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("videasy request: %w", err)
	}
	req.Header.Set("User-Agent", config.DesktopUserAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Origin", c.playerBase)
	req.Header.Set("Referer", c.playerBase+"/")
	if pass != "" {
		req.Header.Set("x-cap-pass", pass)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("videasy request %s: %w", target, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("videasy read body: %w", err)
	}
	return body, resp.StatusCode, nil
}
