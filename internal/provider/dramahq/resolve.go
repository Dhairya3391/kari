package dramahq

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"kari/internal/config"
	"kari/internal/httpclient"
	"kari/internal/lang"
	"kari/internal/provider"
	"kari/internal/provider/kit"
)

var reInitialData = regexp.MustCompile(`(?s)<script[^>]*id="dhq-initial-data"[^>]*>(.*?)</script>`)

type watchPageData struct {
	Kind        string          `json:"kind"`
	MediaType   string          `json:"mediaType"`
	TMDBID      any             `json:"tmdbId"`
	AnilistID   any             `json:"anilistId"`
	CleanSlug   string          `json:"cleanSlug"`
	Season      any             `json:"season"`
	Episode     any             `json:"episode"`
	Detail      json.RawMessage `json:"detail"`
	WarmPayload *warmPayload    `json:"warmPayload"`
	LockedInfo  *lockedInfo     `json:"lockedInfo"`
}

type lockedInfo struct {
	IsLocked bool `json:"isLocked"`
	Locked   bool `json:"locked"`
}

type warmPayload struct {
	StreamURL           string          `json:"streamUrl"`
	AudioLanguageGroups []audioGroup    `json:"audioLanguageGroups"`
	SubtitleTracks      []subtitleTrack `json:"subtitleTracks"`
	SkipSegments        []skipSegment   `json:"skipSegments"`
	Providers           []providerInfo  `json:"providers"`
}

type providerInfo struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Name   string `json:"name"`
	Server string `json:"server"`
}

type audioGroup struct {
	Label        string       `json:"label"`
	Language     string       `json:"language"`
	LanguageCode string       `json:"languageCode"`
	IsOriginal   bool         `json:"isOriginal"`
	Servers      []warmServer `json:"servers"`
}

type warmServer struct {
	ProviderID   string        `json:"providerId"`
	Server       string        `json:"server"`
	Format       string        `json:"format"`
	DeliveryTier int           `json:"deliveryTier"`
	StreamURL    string        `json:"streamUrl"`
	Bridge       string        `json:"bridge"`
	Qualities    []warmQuality `json:"qualities"`
}

type warmQuality struct {
	Quality    string `json:"quality"`
	URL        string `json:"url"`
	DirectURL  string `json:"directUrl"`
	Height     int    `json:"height"`
	Bandwidth  int    `json:"bandwidth"`
	AudioIndex *int   `json:"audioIndex"`
}

type subtitleTrack struct {
	ID       string `json:"id"`
	URL      string `json:"url"`
	Src      string `json:"src"`
	Language string `json:"language"`
	Lang     string `json:"lang"`
	Label    string `json:"label"`
	Default  bool   `json:"default"`
	Source   string `json:"source"`
	Provider string `json:"provider"`
}

type skipSegment struct {
	Type    string  `json:"type"`
	StartMS float64 `json:"start_ms"`
	EndMS   float64 `json:"end_ms"`
}

// ResolveSource implements provider.EpisodeSource.
func (c *Client) ResolveSource(ctx context.Context, mediaID string, episode provider.Episode) ([]provider.MediaSource, error) {
	if h, ok := parseHandle(episode.ID); ok {
		switch h.kind {
		case "anime":
			return c.resolveAnime(ctx, h.anilistID, h.episode, h.audio)
		case "tv":
			return c.resolveTVMovie(ctx, "tv", h.tmdbID, h.season, h.episode)
		case "movie":
			return c.resolveTVMovie(ctx, "movie", h.tmdbID, 0, 0)
		}
	}
	if raw := strings.TrimSpace(episode.ID); strings.Contains(raw, "/watch/") {
		return c.resolveWatchPage(ctx, c.absURL(raw))
	}
	// Cross-provider or unknown handle: infer kind.
	tmdbID := episode.TMDBID
	if tmdbID <= 0 {
		tmdbID, _ = strconv.Atoi(strings.TrimSpace(mediaID))
	}
	mediaIDInt, _ := strconv.Atoi(strings.TrimSpace(mediaID))
	if tmdbID > 0 && (episode.Season > 0 || episode.Episode > 0) {
		return c.resolveTVMovie(ctx, "tv", tmdbID, episode.Season, episode.Episode)
	}
	if tmdbID > 0 && episode.Season == 0 && episode.Episode == 0 {
		// Could be movie; try movie detail first.
		srcs, err := c.resolveTVMovie(ctx, "movie", tmdbID, 0, 0)
		if err == nil {
			return srcs, nil
		}
		// Fall through to anime only when the movie is absent; keep real upstream
		// failures (blocked/rate-limit/timeout) so they are not masked as wrong-ID hits.
		if !errors.Is(err, provider.ErrNotFound) && !errors.Is(err, provider.ErrNoSources) {
			return nil, err
		}
		if mediaIDInt > 0 {
			if as, aerr := c.resolveAnime(ctx, mediaIDInt, episode.Episode, episode.Audio); aerr == nil {
				return as, nil
			}
		}
		return nil, err
	}
	// Anime: use mediaID as AniList ID.
	anilistID := mediaIDInt
	if anilistID <= 0 {
		anilistID = tmdbID
	}
	if anilistID <= 0 {
		return nil, fmt.Errorf("dramahq resolve: cannot determine source id: %w", provider.ErrNoSources)
	}
	// If episode number is missing but it's anime, treat as 1.
	epNum := episode.Episode
	if epNum <= 0 {
		epNum = 1
	}
	return c.resolveAnime(ctx, anilistID, epNum, episode.Audio)
}

type handle struct {
	kind      string
	tmdbID    int
	anilistID int
	season    int
	episode   int
	audio     string
}

func parseHandle(raw string) (handle, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return handle{}, false
	}
	// Accept full URLs or watch paths.
	if strings.Contains(raw, "://") {
		if u, err := url.Parse(raw); err == nil {
			raw = u.Path
		}
	}
	raw = strings.TrimPrefix(raw, "/")
	parts := strings.Split(raw, "/")
	// watch/dramahq/tv/<tmdbID>/<season>/<episode>
	if len(parts) == 6 && parts[0] == "watch" && parts[1] == providerID && parts[2] == "tv" {
		tmdbID, _ := strconv.Atoi(parts[3])
		season, _ := strconv.Atoi(parts[4])
		ep, _ := strconv.Atoi(parts[5])
		if tmdbID > 0 {
			return handle{kind: "tv", tmdbID: tmdbID, season: season, episode: ep}, true
		}
	}
	// watch/dramahq/movie/<tmdbID>
	if len(parts) == 4 && parts[0] == "watch" && parts[1] == providerID && parts[2] == "movie" {
		tmdbID, _ := strconv.Atoi(parts[3])
		if tmdbID > 0 {
			return handle{kind: "movie", tmdbID: tmdbID}, true
		}
	}
	// watch/dramahq/anime/<anilistID>/<audio>/<episode>
	if len(parts) == 6 && parts[0] == "watch" && parts[1] == providerID && parts[2] == "anime" {
		anilistID, _ := strconv.Atoi(parts[3])
		audio := strings.ToLower(strings.TrimSpace(parts[4]))
		ep, _ := strconv.Atoi(parts[5])
		if anilistID > 0 {
			return handle{kind: "anime", anilistID: anilistID, audio: audio, episode: ep}, true
		}
	}
	// Also accept real watch paths /watch/drama/<slug>/season-1/episode-1 etc by not parsing as our handle.
	return handle{}, false
}

func (c *Client) resolveTVMovie(ctx context.Context, kind string, tmdbID, season, episode int) ([]provider.MediaSource, error) {
	if tmdbID <= 0 {
		return nil, fmt.Errorf("dramahq resolve: invalid tmdb id: %w", provider.ErrNoSources)
	}
	var detailPath string
	if kind == "movie" {
		detailPath = fmt.Sprintf("/api/v1/catalog/detail/movie/%d", tmdbID)
	} else {
		detailPath = fmt.Sprintf("/api/v1/catalog/detail/tv/%d", tmdbID)
	}
	var detail map[string]any
	if err := c.getJSON(ctx, c.base+detailPath, &detail, map[string]string{"Accept": "application/json"}); err != nil {
		return nil, fmt.Errorf("dramahq resolve detail: %w", err)
	}
	slug, _ := detail["slug"].(string)
	watchURL, _ := detail["watchUrl"].(string)
	watchURL = strings.TrimSpace(watchURL)
	slug = strings.TrimSpace(slug)
	var path string
	switch kind {
	case "movie":
		if watchURL != "" {
			path = watchURL
		} else if slug != "" {
			path = "/watch/movie/" + url.PathEscape(slug)
		}
	default:
		if season <= 0 {
			season = 1
		}
		if episode <= 0 {
			episode = 1
		}
		if slug != "" {
			path = fmt.Sprintf("/watch/drama/%s/season-%d/episode-%d", url.PathEscape(slug), season, episode)
		} else if watchURL != "" {
			// watchURL may be show root; append season/episode.
			base := strings.TrimRight(watchURL, "/")
			path = fmt.Sprintf("%s/season-%d/episode-%d", base, season, episode)
		}
	}
	if path == "" {
		return nil, fmt.Errorf("dramahq resolve: missing watch url: %w", provider.ErrNoSources)
	}
	return c.resolveWatchPage(ctx, c.absURL(path))
}

func (c *Client) resolveWatchPage(ctx context.Context, watchURL string) ([]provider.MediaSource, error) {
	if !c.sameHost(watchURL) {
		return nil, fmt.Errorf("dramahq resolve: unexpected watch host: %w", provider.ErrUpstreamChanged)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, watchURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	req.Header.Set("Referer", c.base+"/")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, provider.ErrNotFound
	}
	if resp.StatusCode == http.StatusForbidden {
		return nil, provider.ErrBlocked
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, provider.ErrRateLimited
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &provider.HTTPError{Code: resp.StatusCode, URL: watchURL}
	}
	body, err := httpclient.ReadCapped(resp)
	if err != nil {
		return nil, err
	}
	m := reInitialData.FindSubmatch(body)
	if len(m) < 2 {
		return nil, fmt.Errorf("dramahq resolve: missing initial data: %w", provider.ErrUpstreamChanged)
	}
	var page watchPageData
	if err := json.Unmarshal(bytes.TrimSpace(m[1]), &page); err != nil {
		return nil, fmt.Errorf("dramahq resolve: decode initial data: %w", err)
	}
	if page.LockedInfo != nil && (page.LockedInfo.IsLocked || page.LockedInfo.Locked) {
		return nil, provider.ErrAudioUnavailable
	}
	if page.WarmPayload == nil {
		// Some anime watch pages have null warmPayload and rely on streams API;
		// TV/movie without warmPayload means no direct sources.
		return nil, provider.ErrNoSources
	}
	sources := c.sourcesFromWarmPayload(ctx, page.WarmPayload, watchURL)
	if len(sources) == 0 {
		return nil, provider.ErrNoSources
	}
	return sources, nil
}

type vegaMasterEntry struct {
	src   provider.MediaSource
	langs []string
}

func (c *Client) sourcesFromWarmPayload(ctx context.Context, wp *warmPayload, watchURL string) []provider.MediaSource {
	defaultServerLabel := "Alpha"
	if len(wp.Providers) > 0 {
		p := wp.Providers[0]
		if v := firstNonEmpty(p.Label, p.Name, p.Server); v != "" {
			defaultServerLabel = v
		}
	}
	skipTimes := skipTimesFromSegments(wp.SkipSegments)
	subs := c.normalizeWarmSubtitles(wp.SubtitleTracks, watchURL)
	out := make([]provider.MediaSource, 0)
	seen := map[string]struct{}{}
	vegaMasters := map[string]*vegaMasterEntry{}
	var vegaOrder []string
	for _, group := range wp.AudioLanguageGroups {
		groupLabel := firstNonEmpty(group.Label, group.Language, "Original")
		langCode := lang.FromLabel(groupLabel)
		if langCode == "" {
			langCode = lang.FromLabel(group.LanguageCode)
		}
		langCode = lang.Normalize(langCode)
		for _, srv := range group.Servers {
			serverID := canonicalServerID(firstNonEmpty(srv.ProviderID, srv.Server))
			serverLabel := serverDisplayLabel(serverID, firstNonEmpty(srv.Server, srv.ProviderID))
			if serverLabel == "" {
				serverLabel = defaultServerLabel
			}
			qualities := srv.Qualities
			if len(qualities) == 0 && strings.TrimSpace(srv.StreamURL) != "" {
				qualities = []warmQuality{{Quality: "Auto", URL: srv.StreamURL}}
			}
			for _, q := range qualities {
				rawURL := selectWarmURL(serverID, srv, q)
				rawURL = strings.TrimSpace(rawURL)
				if rawURL == "" || shouldSkipWarmURL(rawURL) {
					continue
				}
				resolved := c.absURL(rawURL)
				if resolved == "" {
					continue
				}
				quality := strings.TrimSpace(q.Quality)
				if quality == "" || kit.IsAdaptiveQuality(quality) {
					quality = "Auto"
				}
				if serverID == "play4u" {
					entry := vegaMasters[resolved]
					if entry == nil {
						entry = &vegaMasterEntry{src: provider.MediaSource{
							URL:       resolved,
							Quality:   quality,
							Resolver:  providerID,
							Backend:   serverLabel,
							Type:      provider.SourceTypeHLS,
							Subtitles: append([]provider.SubtitleOption(nil), subs...),
							Audio:     provider.AudioInfo{Track: provider.TrackUnknown},
							SkipTimes: cloneSkipTimes(skipTimes),
						}}
						if q.Height > 0 {
							entry.src.Height = q.Height
						} else {
							entry.src.Height = kit.QualityHeight(quality)
						}
						if q.Bandwidth > 0 {
							entry.src.Bitrate = q.Bandwidth
						}
						c.applyVegaTransport(&entry.src)
						vegaMasters[resolved] = entry
						vegaOrder = append(vegaOrder, resolved)
					}
					entry.langs = appendUniqueString(entry.langs, langCode)
					continue
				}
				qType := warmSourceType(srv.Format, resolved)
				key := strings.ToLower(serverID) + "::" + strings.ToLower(groupLabel) + "::" + strings.ToLower(quality) + "::" + resolved
				if _, ok := seen[key]; ok {
					continue
				}
				seen[key] = struct{}{}
				src := provider.MediaSource{
					URL:       resolved,
					Quality:   quality,
					Resolver:  providerID,
					Backend:   serverLabel,
					Referer:   watchURL,
					Type:      qType,
					Subtitles: append([]provider.SubtitleOption(nil), subs...),
					Language:  langCode,
					Audio:     provider.AudioInfo{Track: provider.TrackUnknown},
					SkipTimes: cloneSkipTimes(skipTimes),
				}
				if q.Height > 0 {
					src.Height = q.Height
				} else {
					src.Height = kit.QualityHeight(quality)
				}
				if langCode != "" {
					src.Audio.Languages = []string{langCode}
					src.PreferredAudio = langCode
				}
				if qType == "dash" {
					src.ExtraArgs = []string{"--demuxer=lavf", "--demuxer-lavf-format=dash"}
				}
				out = append(out, src)
			}
		}
	}
	for _, masterURL := range vegaOrder {
		entry := vegaMasters[masterURL]
		src := entry.src
		if len(entry.langs) > 0 {
			src.Audio.Languages = append([]string(nil), entry.langs...)
			src.PreferredAudio = entry.langs[0]
			src.AudioLabel = lang.Names(entry.langs)
		}
		out = append(out, c.expandVegaMaster(ctx, src)...)
	}
	if len(out) == 0 && strings.TrimSpace(wp.StreamURL) != "" {
		raw := strings.TrimSpace(wp.StreamURL)
		resolved := c.absURL(raw)
		if resolved != "" && !isObfuscatedBridgeURL(resolved) {
			qType := warmSourceType("", resolved)
			src := provider.MediaSource{
				URL:       resolved,
				Quality:   "Auto",
				Resolver:  providerID,
				Backend:   defaultServerLabel,
				Referer:   watchURL,
				Type:      qType,
				Subtitles: append([]provider.SubtitleOption(nil), subs...),
				Language:  lang.Normalize(lang.FromLabel("Original")),
				Audio:     provider.AudioInfo{Track: provider.TrackUnknown},
				SkipTimes: cloneSkipTimes(skipTimes),
			}
			if src.Language == "" {
				src.Language = ""
			} else {
				src.Audio.Languages = []string{src.Language}
				src.PreferredAudio = src.Language
			}
			if qType == "dash" {
				src.ExtraArgs = []string{"--demuxer=lavf", "--demuxer-lavf-format=dash"}
			}
			out = append(out, src)
		}
	}
	return kit.DedupeSources(out)
}

func cloneSkipTimes(s *provider.SkipTimes) *provider.SkipTimes {
	if s == nil {
		return nil
	}
	v := *s
	return &v
}

func selectWarmURL(serverID string, srv warmServer, q warmQuality) string {
	serverStream := strings.TrimSpace(srv.StreamURL)
	qualityURL := strings.TrimSpace(q.URL)
	directURL := strings.TrimSpace(q.DirectURL)
	// MXPlayer special: use server.streamUrl when it contains /api/v1/manifest/mxplayer/
	if serverID == "mxplayer" && strings.Contains(serverStream, "/api/v1/manifest/mxplayer/") {
		return serverStream
	}
	// Direct URL substitution only for safe cases.
	switch serverID {
	case "kisskh":
		if warmSourceType(srv.Format, qualityURL) == provider.SourceTypeMP4 && isHost(qualityURL, "videocdndelivery", ".site") {
			return qualityURL
		}
	case "moviebox":
		if warmSourceType(srv.Format, qualityURL) == provider.SourceTypeMP4 && strings.Contains(strings.ToLower(qualityURL), "macdn.hakunaymatata.com") && !strings.Contains(strings.ToLower(qualityURL), "hevc") {
			return qualityURL
		}
	case "onetouchtv":
		if warmSourceType(srv.Format, qualityURL) == provider.SourceTypeHLS && isHost(qualityURL, "hitv", ".ltd") {
			return qualityURL
		}
	}
	if qualityURL != "" {
		return qualityURL
	}
	if directURL != "" {
		return directURL
	}
	return serverStream
}

func isHost(raw, prefix, suffix string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	// prefix may include regex-like digit pattern in spec; handle videocdndelivery\d*.site
	if prefix == "videocdndelivery" && suffix == ".site" {
		return strings.HasPrefix(host, "videocdndelivery") && strings.HasSuffix(host, ".site")
	}
	return strings.HasPrefix(host, prefix) && strings.HasSuffix(host, suffix)
}

func (c *Client) vegaReferer() string {
	return c.base + "/_v/r?c=play4u.org"
}

func (c *Client) applyVegaTransport(src *provider.MediaSource) {
	src.Referer = c.vegaReferer()
	src.UserAgent = config.DesktopUserAgent
	src.SuppressOrigin = true
	src.ExtraArgs = []string{
		"--demuxer=lavf",
		"--demuxer-lavf-format=hls",
		"--demuxer-lavf-o=extension_picky=0",
	}
}

func (c *Client) expandVegaMaster(ctx context.Context, src provider.MediaSource) []provider.MediaSource {
	variants, audio, err := kit.ParseHLSMaster(ctx, c.http, src.URL, map[string]string{
		"Referer": src.Referer,
	})
	if err != nil {
		var coded provider.StatusCodedError
		if errors.As(err, &coded) && coded.StatusCode() == http.StatusForbidden {
			return nil
		}
		return []provider.MediaSource{src}
	}
	if len(variants) == 0 {
		return []provider.MediaSource{src}
	}
	audioTracks := make([]provider.AudioTrackRef, 0, len(audio))
	audioCodes := make([]string, 0, len(audio))
	for _, rendition := range audio {
		if rendition.URL != "" {
			audioTracks = append(audioTracks, provider.AudioTrackRef{URL: rendition.URL, Code: rendition.Code})
		}
		audioCodes = appendUniqueString(audioCodes, rendition.Code)
	}
	out := make([]provider.MediaSource, 0, len(variants))
	for _, variant := range variants {
		playable := src
		playable.URL = variant.URL
		playable.ManifestURL = src.URL
		playable.Bitrate = variant.Bandwidth
		if len(audioTracks) > 0 {
			playable.AudioTracks = append([]provider.AudioTrackRef(nil), audioTracks...)
		}
		if len(audioCodes) > 0 {
			playable.Audio.Languages = append([]string(nil), audioCodes...)
			playable.PreferredAudio = audioCodes[0]
			playable.AudioLabel = lang.Names(audioCodes)
		}
		height := kit.CredibleHeight(variant.Height, variant.Codecs)
		if height > 0 {
			playable.Height = height
			playable.Quality = kit.QualityLabelFromHeight(height)
		} else {
			playable.Height = 0
			playable.Quality = "Auto"
		}
		out = append(out, playable)
	}
	return out
}

func appendUniqueString(values []string, value string) []string {
	if value == "" {
		return values
	}
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func shouldSkipWarmURL(rawURL string) bool {
	return isObfuscatedBridgeURL(rawURL)
}

func isObfuscatedBridgeURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.Contains(lower, "uprising.best/range/")
}

func warmSourceType(format, rawURL string) string {
	f := strings.ToLower(strings.TrimSpace(format))
	u := strings.ToLower(strings.TrimSpace(rawURL))
	if i := strings.IndexByte(u, '?'); i >= 0 {
		u = u[:i]
	}
	if f == "dash" || strings.HasSuffix(u, ".mpd") || strings.Contains(u, "/dash/") {
		return "dash"
	}
	if f == "mp4" || strings.HasSuffix(u, ".mp4") || strings.Contains(u, "/mp4/") {
		return provider.SourceTypeMP4
	}
	return provider.SourceTypeHLS
}

func canonicalServerID(raw string) string {
	id := strings.ToLower(strings.TrimSpace(raw))
	switch id {
	case "delta":
		return "delta"
	case "sirius", "anipm":
		return "sirius"
	case "play4u", "vega", "p4u":
		return "play4u"
	case "castle", "andromeda", "server 5", "5":
		return "castle"
	case "mxplayer", "mx player", "mx", "gamma", "server 3", "3":
		return "mxplayer"
	case "onetouchtv", "onetouch", "orbit", "server 4", "4":
		return "onetouchtv"
	case "kisskh", "beta", "server 2", "2":
		return "kisskh"
	case "moviebox", "alpha", "server 1", "1":
		return "moviebox"
	default:
		return id
	}
}

func serverDisplayLabel(serverID, raw string) string {
	switch canonicalServerID(serverID) {
	case "delta":
		return "Delta"
	case "sirius":
		return "Sirius"
	case "play4u":
		return "Vega"
	case "castle":
		return "Andromeda"
	case "mxplayer":
		return "Gamma"
	case "onetouchtv":
		return "Orbit"
	case "kisskh":
		return "Beta"
	case "moviebox":
		return "Alpha"
	}
	v := strings.TrimSpace(raw)
	if v == "" {
		return "HD Source"
	}
	return v
}

func (c *Client) normalizeWarmSubtitles(tracks []subtitleTrack, watchURL string) []provider.SubtitleOption {
	out := make([]provider.SubtitleOption, 0, len(tracks))
	seen := map[string]struct{}{}
	for _, t := range tracks {
		raw := strings.TrimSpace(firstNonEmpty(t.Src, t.URL))
		if raw == "" {
			continue
		}
		raw = c.wrapSubtitleURL(raw)
		resolved := c.absURL(raw)
		if resolved == "" {
			continue
		}
		label := firstNonEmpty(t.Label, t.Language, t.Lang)
		code := lang.Normalize(lang.FromLabel(label))
		if code == "" {
			code = lang.FromCodeOrLabel(firstNonEmpty(t.Lang, t.Language), label)
		}
		if code == "" {
			code = "und"
		}
		key := strings.ToLower(resolved) + "|" + code
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		referer := ""
		if canonicalServerID(firstNonEmpty(t.Source, t.Provider)) == "play4u" {
			referer = c.vegaReferer()
		}
		out = append(out, provider.SubtitleOption{URL: resolved, Language: code, Default: t.Default, Referer: referer})
	}
	// keep stable order; default first is nice but not required
	sort.SliceStable(out, func(i, j int) bool { return out[i].Default && !out[j].Default })
	_ = watchURL
	return out
}

func (c *Client) wrapSubtitleURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.Contains(raw, "/api/v1/subtitles/castle?") {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	host := strings.ToLower(u.Hostname())
	if host == "bhcxy.com" || strings.HasSuffix(host, ".bhcxy.com") || host == "fodcyy.com" || strings.HasSuffix(host, ".fodcyy.com") {
		return c.base + "/api/v1/subtitles/castle?url=" + url.QueryEscape(raw)
	}
	return raw
}

func skipTimesFromSegments(segs []skipSegment) *provider.SkipTimes {
	st := &provider.SkipTimes{Source: providerID, OpStart: -1, OpEnd: -1, EdStart: -1, EdEnd: -1, RecapStart: -1, RecapEnd: -1, PreviewStart: -1, PreviewEnd: -1}
	any := false
	for _, seg := range segs {
		start := seg.StartMS / 1000
		end := seg.EndMS / 1000
		if end <= start {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(seg.Type)) {
		case "recap":
			st.RecapStart, st.RecapEnd, any = start, end, true
		case "outro", "credits":
			st.EdStart, st.EdEnd, any = start, end, true
		case "preview":
			st.PreviewStart, st.PreviewEnd, any = start, end, true
		default: // intro
			st.OpStart, st.OpEnd, any = start, end, true
		}
	}
	if !any {
		return nil
	}
	return st
}

func (c *Client) absURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if u.IsAbs() {
		return u.String()
	}
	base, err := url.Parse(c.base)
	if err != nil {
		return raw
	}
	return base.ResolveReference(u).String()
}

func (c *Client) sameHost(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !u.IsAbs() {
		return false
	}
	base, err := url.Parse(c.base)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Hostname(), base.Hostname()) && u.Scheme == base.Scheme
}

type animeStreamsResponse struct {
	Sources      []animeSource   `json:"sources"`
	Subtitles    []animeSubtitle `json:"subtitles"`
	SkipSegments []skipSegment   `json:"skipSegments"`
}

type animeStreamLine struct {
	Server       string          `json:"server"`
	Sources      []animeSource   `json:"sources"`
	Subtitles    []animeSubtitle `json:"subtitles"`
	Done         bool            `json:"done"`
	SkipSegments []skipSegment   `json:"skipSegments"`
}

type animeSource struct {
	URL           string `json:"url"`
	Type          string `json:"type"`
	Quality       string `json:"quality"`
	AudioLanguage string `json:"audioLanguage"`
	Server        string `json:"server"`
	InPlaceHLS    bool   `json:"inPlaceHls"`
	Provider      struct {
		Name string `json:"name"`
	} `json:"provider"`
}

type animeSubtitle struct {
	ID       string `json:"id"`
	URL      string `json:"url"`
	Language string `json:"language"`
	LangCode string `json:"langCode"`
	Label    string `json:"label"`
	Provider string `json:"provider"`
	Format   string `json:"format"`
	Hi       bool   `json:"hi"`
	Forced   bool   `json:"forced"`
}

func (c *Client) resolveAnime(ctx context.Context, anilistID, episode int, audio string) ([]provider.MediaSource, error) {
	if anilistID <= 0 {
		return nil, fmt.Errorf("dramahq resolve anime: invalid id: %w", provider.ErrNoSources)
	}
	if episode <= 0 {
		episode = 1
	}
	sources, err := c.fetchAnimeStreams(ctx, anilistID, episode, false, audio)
	if err != nil && (errors.Is(err, provider.ErrBlocked) || errors.Is(err, provider.ErrNotFound)) {
		sources, err = c.fetchAnimeStreams(ctx, anilistID, episode, true, audio)
	}
	if err != nil {
		return nil, err
	}
	if len(sources) == 0 {
		if strings.EqualFold(strings.TrimSpace(audio), provider.AudioDub) {
			return nil, fmt.Errorf("dramahq resolve anime: no dub source: %w", provider.ErrAudioUnavailable)
		}
		return nil, provider.ErrNoSources
	}
	return sources, nil
}

func (c *Client) fetchAnimeStreams(ctx context.Context, anilistID, episode int, refresh bool, audio string) ([]provider.MediaSource, error) {
	target := fmt.Sprintf("%s/api/v1/anime/streams?id=%d&episode=%d", c.base, anilistID, episode)
	if refresh {
		target += "&refresh=1"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/x-ndjson, application/json")
	req.Header.Set("Referer", c.base+"/")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		return nil, provider.ErrBlocked
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil, provider.ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &provider.HTTPError{Code: resp.StatusCode, URL: target}
	}
	body, err := httpclient.ReadCapped(resp)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, provider.ErrNoSources
	}
	// HTML/challenge
	if bytes.HasPrefix(trimmed, []byte("<")) {
		return nil, provider.ErrBlocked
	}
	// Try plain JSON first.
	var plain animeStreamsResponse
	if err := json.Unmarshal(trimmed, &plain); err == nil && (len(plain.Sources) > 0 || len(plain.Subtitles) > 0 || len(plain.SkipSegments) > 0) {
		return c.buildAnimeSources(ctx, plain.Sources, plain.Subtitles, plain.SkipSegments, audio), nil
	}
	// NDJSON.
	var allSources []animeSource
	var allSubs []animeSubtitle
	var skipSegs []skipSegment
	scanner := bufio.NewScanner(bytes.NewReader(trimmed))
	// increase buffer for long lines
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 2*1024*1024)
	parsedAny := false
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var row animeStreamLine
		if err := json.Unmarshal(line, &row); err != nil {
			// could be plain json object split oddly; ignore bad lines
			continue
		}
		parsedAny = true
		if len(row.Sources) > 0 {
			allSources = append(allSources, row.Sources...)
		}
		if len(row.Subtitles) > 0 {
			allSubs = append(allSubs, row.Subtitles...)
		}
		if len(row.SkipSegments) > 0 {
			skipSegs = row.SkipSegments
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("dramahq anime streams: %w", err)
	}
	if !parsedAny {
		// Maybe a JSON object with different shape (no sources key matched above).
		var single animeStreamLine
		if err := json.Unmarshal(trimmed, &single); err == nil {
			allSources = append(allSources, single.Sources...)
			allSubs = append(allSubs, single.Subtitles...)
			if len(single.SkipSegments) > 0 {
				skipSegs = single.SkipSegments
			}
			parsedAny = true
		}
	}
	if !parsedAny {
		return nil, provider.ErrUpstreamChanged
	}
	sources := c.buildAnimeSources(ctx, allSources, allSubs, skipSegs, audio)
	if len(sources) == 0 {
		return nil, provider.ErrNoSources
	}
	return sources, nil
}

func (c *Client) buildAnimeSources(ctx context.Context, items []animeSource, subs []animeSubtitle, skipSegs []skipSegment, audio string) []provider.MediaSource {
	skipTimes := skipTimesFromSegments(skipSegs)
	subOpts := c.normalizeAnimeSubtitles(subs)
	out := make([]provider.MediaSource, 0, len(items))
	seen := map[string]struct{}{}
	for _, item := range items {
		src, ok := c.normalizeAnimeSource(item, subOpts, skipTimes, audio)
		if !ok {
			continue
		}
		expanded := []provider.MediaSource{src}
		if src.Backend == serverDisplayLabel("play4u", "") {
			expanded = c.expandVegaMaster(ctx, src)
		}
		for _, candidate := range expanded {
			key := strings.ToLower(candidate.Backend) + "|" + strings.ToLower(candidate.URL) + "|" + strings.ToLower(candidate.Quality)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, candidate)
		}
	}
	return kit.DedupeSources(out)
}

func (c *Client) normalizeAnimeSource(item animeSource, subs []provider.SubtitleOption, skipTimes *provider.SkipTimes, audio string) (provider.MediaSource, bool) {
	rawURL := strings.TrimSpace(item.URL)
	if rawURL == "" || isObfuscatedBridgeURL(rawURL) {
		return provider.MediaSource{}, false
	}
	serverRaw := firstNonEmpty(item.Server, item.Provider.Name)
	serverID := canonicalServerID(serverRaw)
	resolved := c.absURL(rawURL)
	if resolved == "" {
		return provider.MediaSource{}, false
	}
	quality := strings.TrimSpace(item.Quality)
	if quality == "" {
		quality = "Auto"
	}
	langCode := lang.Normalize(lang.FromLabel(item.AudioLanguage))
	if langCode == "" {
		langCode = lang.FromCodeOrLabel("", item.AudioLanguage)
	}
	requested := strings.ToLower(strings.TrimSpace(audio))
	track := provider.TrackUnknown
	switch requested {
	case provider.AudioDub:
		track = provider.TrackDub
		if langCode == "ja" {
			return provider.MediaSource{}, false
		}
	case provider.AudioSub:
		track = provider.TrackSub
	}
	lowerServer := strings.ToLower(strings.TrimSpace(serverRaw))
	if lowerServer == "sirius" || item.InPlaceHLS {
		serverID = "sirius"
	}
	src := provider.MediaSource{
		URL:       resolved,
		Quality:   quality,
		Resolver:  providerID,
		Backend:   serverDisplayLabel(serverID, serverRaw),
		Type:      provider.SourceTypeHLS,
		Subtitles: append([]provider.SubtitleOption(nil), subs...),
		Language:  langCode,
		Audio:     provider.AudioInfo{Track: track},
		SkipTimes: cloneSkipTimes(skipTimes),
	}
	if langCode != "" {
		src.Audio.Languages = []string{langCode}
		src.PreferredAudio = langCode
	}
	// type from item if explicit dash/mp4
	if strings.EqualFold(item.Type, "dash") || warmSourceType(item.Type, resolved) == "dash" {
		src.Type = "dash"
		src.ExtraArgs = []string{"--demuxer=lavf", "--demuxer-lavf-format=dash"}
	} else if warmSourceType(item.Type, resolved) == provider.SourceTypeMP4 {
		src.Type = provider.SourceTypeMP4
	}
	if serverID == "play4u" {
		c.applyVegaTransport(&src)
	}
	src.Height = kit.QualityHeight(quality)
	return src, true
}

func (c *Client) normalizeAnimeSubtitles(items []animeSubtitle) []provider.SubtitleOption {
	out := make([]provider.SubtitleOption, 0, len(items))
	seen := map[string]struct{}{}
	for _, item := range items {
		raw := strings.TrimSpace(item.URL)
		if raw == "" {
			continue
		}
		resolved := c.absURL(c.wrapSubtitleURL(raw))
		if resolved == "" {
			continue
		}
		label := firstNonEmpty(item.Label, item.Language, item.LangCode, "English")
		code := lang.FromCodeOrLabel(firstNonEmpty(item.LangCode, item.Language), label)
		if code == "" {
			code = lang.Normalize(lang.FromLabel(label))
		}
		if code == "" {
			code = "und"
		}
		key := strings.ToLower(resolved) + "|" + code
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		referer := ""
		if canonicalServerID(item.Provider) == "play4u" {
			referer = c.vegaReferer()
		}
		out = append(out, provider.SubtitleOption{URL: resolved, Language: code, Referer: referer})
	}
	return out
}
