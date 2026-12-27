package anivault

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"kari/internal/config"
	"kari/internal/lang"
	"kari/internal/provider"
	"kari/internal/provider/kit"
)

// ResolveSource fans out over AniVault's stream lanes for one episode and
// returns the directly playable streams with proxy URLs unwrapped.
func (c *Client) ResolveSource(ctx context.Context, mediaID string, episode provider.Episode) ([]provider.MediaSource, error) {
	handle := kit.ParseHandle(mediaID, episode.ID, episode.Audio, episode.Episode, providerID)
	if handle.Number <= 0 {
		return nil, fmt.Errorf("anivault resolve: invalid episode parameters")
	}
	audio := strings.ToLower(strings.TrimSpace(handle.Category))
	if audio != provider.AudioDub {
		audio = provider.AudioSub
	}
	shortID, err := c.shortIDForEpisode(ctx, mediaID, episode)
	if err != nil {
		return nil, fmt.Errorf("anivault resolve: %w", err)
	}
	avLog.Debug("resolve start", "shortID", shortID, "episode", handle.Number, "audio", audio)

	lanes := []streamLane{
		{
			name:            "megaplay",
			path:            "/mapped_provider_stream.php",
			fixed:           map[string]string{"source": "megaplay"},
			fallbackBackend: "MegaPlay Direct",
		},
		{
			name:            "zokoanime",
			path:            "/mapped_provider_stream.php",
			fixed:           map[string]string{"source": "zokoanime"},
			fallbackBackend: "ZokoAnime",
		},
		{
			name:            "hydrax",
			path:            "/direct_stream.php",
			fixed:           map[string]string{"server": "hydrax"},
			fallbackBackend: "Hydrax",
		},
		{
			name:            "alibaba",
			path:            "/direct_stream.php",
			fixed:           map[string]string{"server": "alibaba"},
			fallbackBackend: "Cloud MP4",
		},
		{
			name:            "reanime",
			path:            "/reanime_stream.php",
			fixed:           map[string]string{"anime": "0"},
			fallbackBackend: "ReAnime",
		},
		{
			name:            "animeheaven",
			path:            "/animeheaven_stream.php",
			fixed:           map[string]string{"anime": "0"},
			fallbackBackend: "AnimeHeaven",
		},
	}

	outcomes := make([]laneOutcome, len(lanes))
	var wg sync.WaitGroup
	for i, lane := range lanes {
		wg.Add(1)
		go func(i int, lane streamLane) {
			defer wg.Done()
			outcomes[i] = c.resolveLane(ctx, lane, shortID, handle.Number, audio)
		}(i, lane)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var (
		all           []provider.MediaSource
		lastErr       error
		allDefinitive = len(outcomes) > 0
	)
	for i, outcome := range outcomes {
		if outcome.err != nil {
			lastErr = outcome.err
			avLog.Debug("stream lane failed", "lane", lanes[i].name, "err", outcome.err)
		}
		if !outcome.definitive {
			allDefinitive = false
		}
		all = append(all, outcome.sources...)
	}
	all = kit.DedupeSources(provider.FilterDirectSources(all))
	if len(all) > 0 {
		avLog.Debug("resolve done", "shortID", shortID, "episode", handle.Number, "sources", len(all))
		return all, nil
	}
	if audio == provider.AudioDub && allDefinitive {
		return nil, fmt.Errorf("anivault resolve: no dub source: %w", provider.ErrAudioUnavailable)
	}
	if lastErr != nil {
		return nil, fmt.Errorf("anivault resolve: %w", lastErr)
	}
	return nil, provider.ErrNoSources
}

// shortIDForEpisode resolves the Hoshika short ID for one resolve call. Own
// handles carry it in the episode ID; foreign episodes resolve through the
// AniList-keyed media ID.
func (c *Client) shortIDForEpisode(ctx context.Context, mediaID string, episode provider.Episode) (string, error) {
	episodeID := strings.TrimSpace(episode.ID)
	parts := strings.Split(episodeID, "/")
	if len(parts) >= 5 && parts[0] == "watch" && parts[1] == providerID {
		if id := strings.TrimSpace(parts[2]); id != "" {
			return id, nil
		}
	}
	// Foreign titles are routed with the AniList id as mediaID; own titles
	// with a slashless episode ID still carry the Hoshika short id directly.
	if !strings.Contains(episodeID, "/") {
		if id := strings.TrimSpace(mediaID); id != "" {
			return id, nil
		}
	}
	return c.resolveAniListID(ctx, strings.TrimSpace(mediaID))
}

// streamLane describes one AniVault stream endpoint queried during resolution.
type streamLane struct {
	name            string
	path            string
	fixed           map[string]string
	fallbackBackend string
}

// laneOutcome carries one lane's sources and failure classification.
type laneOutcome struct {
	sources    []provider.MediaSource
	definitive bool
	err        error
}

// resolveLane queries one stream lane and maps its payload into sources.
func (c *Client) resolveLane(ctx context.Context, lane streamLane, shortID string, number int, audio string) laneOutcome {
	values := url.Values{}
	for key, value := range lane.fixed {
		values.Set(key, value)
	}
	values.Set("hoshikaId", shortID)
	values.Set("ep", strconv.Itoa(number))
	values.Set("audio", audio)
	target := c.apiURL(lane.path) + "?" + values.Encode()

	body, status, err := c.getBody(ctx, target)
	if err != nil {
		return laneOutcome{err: err}
	}
	var payload streamResponse
	decodeErr := json.Unmarshal(body, &payload)
	if status != http.StatusOK {
		if decodeErr == nil && strings.TrimSpace(payload.Error) != "" {
			return laneOutcome{definitive: true, err: fmt.Errorf("%s: %s", lane.name, payload.Error)}
		}
		return laneOutcome{err: streamStatusError(status, target)}
	}
	if decodeErr != nil {
		return laneOutcome{err: fmt.Errorf("%s: decode response: %w", lane.name, decodeErr)}
	}
	if message := strings.TrimSpace(payload.Error); message != "" {
		return laneOutcome{definitive: true, err: fmt.Errorf("%s: %s", lane.name, message)}
	}
	sources := payload.sources(lane, audio)
	if len(sources) == 0 {
		return laneOutcome{definitive: true, err: fmt.Errorf("%s: no stream: %w", lane.name, provider.ErrNoSources)}
	}
	return laneOutcome{sources: sources}
}

// streamStatusError maps a non-200 lane response without a JSON error onto a
// shared provider error.
func streamStatusError(status int, target string) error {
	switch status {
	case http.StatusNotFound:
		return provider.ErrNotFound
	case http.StatusForbidden:
		return provider.ErrBlocked
	case http.StatusTooManyRequests:
		return provider.ErrRateLimited
	default:
		return &provider.HTTPError{Code: status, URL: redactURL(target)}
	}
}

// sources maps one stream lane payload into directly playable media sources.
func (p *streamResponse) sources(lane streamLane, audio string) []provider.MediaSource {
	if p == nil || p.IframeOnly {
		return nil
	}
	raw := strings.TrimSpace(p.M3U8)
	if raw == "" {
		raw = strings.TrimSpace(p.HLSProxyURL)
	}
	if raw == "" {
		raw = strings.TrimSpace(p.MP4)
	}
	if raw == "" {
		return nil
	}
	target, referer := unwrapProxy(raw)
	if target == "" {
		return nil
	}
	sourceType := streamType(p, target)
	if sourceType == "" {
		return nil
	}
	subtitles := subtitleOptions(p.Subtitles, referer)
	backend := strings.TrimSpace(p.Server)
	if backend == "" {
		backend = lane.fallbackBackend
	}
	subType := ""
	if len(subtitles) > 0 {
		subType = provider.SubTypeSoft
	}
	track := provider.TrackSub
	if audio == provider.AudioDub {
		track = provider.TrackDub
	}
	return []provider.MediaSource{{
		URL:       target,
		Quality:   kit.QualityLabel("", sourceType),
		Backend:   backend,
		Referer:   referer,
		Type:      sourceType,
		Subtitles: subtitles,
		UserAgent: config.DesktopUserAgent,
		Audio:     provider.AudioInfo{Track: track},
		SubType:   subType,
		SkipTimes: skipTimesFrom(p.Intro, p.Outro),
	}}
}

// unwrapProxy resolves AniVault's /api/proxy asset wrapper into the direct CDN
// URL and the Referer the wrapper declared for it.
func unwrapProxy(raw string) (target, referer string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ""
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return raw, ""
	}
	if !strings.Contains(strings.ToLower(parsed.Path), "/proxy/") {
		return raw, ""
	}
	query := parsed.Query()
	target = strings.TrimSpace(query.Get("url"))
	if target == "" {
		return raw, ""
	}
	return target, strings.TrimSpace(query.Get("ref"))
}

// streamType classifies a lane payload for the player layer.
func streamType(payload *streamResponse, target string) string {
	mode := strings.ToLower(strings.TrimSpace(payload.PlaybackMode))
	hasHLS := strings.TrimSpace(payload.M3U8) != "" || strings.TrimSpace(payload.HLSProxyURL) != ""
	hasMP4 := strings.TrimSpace(payload.MP4) != ""
	switch {
	case mode == "mp4" || (hasMP4 && !hasHLS):
		return provider.SourceTypeMP4
	case mode == "hls" || hasHLS || strings.Contains(strings.ToLower(target), ".m3u8"):
		return provider.SourceTypeHLS
	case kit.IsMp4URL(target):
		return provider.SourceTypeMP4
	default:
		return ""
	}
}

// subtitleOptions maps upstream subtitle declarations to direct tracks. The
// preview thumbnail sprite some lanes append as a subtitle is dropped.
func subtitleOptions(tracks []streamSubtitle, fallbackReferer string) []provider.SubtitleOption {
	out := make([]provider.SubtitleOption, 0, len(tracks))
	seen := make(map[string]struct{}, len(tracks))
	for _, track := range tracks {
		raw := strings.TrimSpace(track.URL)
		if raw == "" {
			raw = strings.TrimSpace(track.Src)
		}
		if raw == "" {
			continue
		}
		target, referer := unwrapProxy(raw)
		if target == "" || !kit.IsSubtitleURL(target) {
			continue
		}
		lower := strings.ToLower(target)
		if strings.Contains(lower, "thumbnail") || strings.Contains(lower, "/preview/") {
			continue
		}
		tag := lang.FromCodeOrLabel(strings.TrimSpace(track.Lang), strings.TrimSpace(track.Label))
		if tag == "" || tag == "unknown" {
			continue
		}
		key := target + "\x00" + tag
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		if referer == "" {
			referer = fallbackReferer
		}
		out = append(out, provider.SubtitleOption{
			URL:      target,
			Language: tag,
			Default:  track.Default,
			Referer:  referer,
		})
	}
	return out
}

// skipTimesFrom converts the lane's intro/outro markers into skip bounds.
func skipTimesFrom(intro, outro *skipSegment) *provider.SkipTimes {
	if !validSkipSegment(intro) && !validSkipSegment(outro) {
		return nil
	}
	bounds := &provider.SkipTimes{
		Source:       providerID,
		OpStart:      -1,
		OpEnd:        -1,
		EdStart:      -1,
		EdEnd:        -1,
		RecapStart:   -1,
		RecapEnd:     -1,
		PreviewStart: -1,
		PreviewEnd:   -1,
	}
	if validSkipSegment(intro) {
		bounds.OpStart, bounds.OpEnd = intro.Start, intro.End
	}
	if validSkipSegment(outro) {
		bounds.EdStart, bounds.EdEnd = outro.Start, outro.End
	}
	if !bounds.HasSegments() {
		return nil
	}
	return bounds
}

// validSkipSegment reports whether a skip marker spans a usable interval.
func validSkipSegment(segment *skipSegment) bool {
	return segment != nil && segment.Start >= 0 && segment.End > segment.Start
}

type streamResponse struct {
	Source       string           `json:"source"`
	Server       string           `json:"server"`
	Error        string           `json:"error"`
	M3U8         string           `json:"m3u8"`
	HLSProxyURL  string           `json:"hlsProxyUrl"`
	MP4          string           `json:"mp4"`
	PlaybackMode string           `json:"playbackMode"`
	IframeOnly   bool             `json:"iframeOnly"`
	Subtitles    []streamSubtitle `json:"subtitles"`
	Intro        *skipSegment     `json:"intro"`
	Outro        *skipSegment     `json:"outro"`
}

type streamSubtitle struct {
	URL     string `json:"url"`
	Lang    string `json:"lang"`
	Label   string `json:"label"`
	Default bool   `json:"default"`
	Src     string `json:"src"`
}

type skipSegment struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}
