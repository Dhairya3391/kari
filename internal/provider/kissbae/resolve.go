package kissbae

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"kari/internal/config"
	"kari/internal/httpclient"
	"kari/internal/lang"
	"kari/internal/logging"
	"kari/internal/provider"
	"kari/internal/provider/kit"
)

const (
	slugCacheSize = 256
	// Browser-like vidbolt resolve headers are required: a bare token request
	// is answered with a Cloudflare 403 challenge.
	vidboltSecChUA = `"Chromium";v="134", "Not:A-Brand";v="24", "Google Chrome";v="134"`
)

var (
	reEmbedURL       = regexp.MustCompile(`"embedUrl"\s*:\s*"([^"]+)"`)
	reInitialEpisode = regexp.MustCompile(`"initialEpisodeNumber"\s*:\s*(\d+)`)
	reVidozenState   = regexp.MustCompile(`(?s)window\.VZ\s*=\s*(\{.*?\});\s*</script>`)
	reVidboltToken   = regexp.MustCompile(`__vbTok\s*=\s*"([^"]+)"`)
	reHLSAttribute   = regexp.MustCompile(`([A-Z0-9-]+)="([^"]*)"`)
	reVidzenToken    = regexp.MustCompile(`apiToken[^A-Za-z0-9_.-]*([A-Za-z0-9_.-]+)`)
	reVidlyToken     = regexp.MustCompile(`\btoken\b["\\:\s]+([A-Za-z0-9_.-]+)`)
	reVidLuxToken    = regexp.MustCompile(`requestToken[^A-Za-z0-9_.-]*([A-Za-z0-9_.-]+)`)
)

type searchResponse struct {
	Results []struct {
		Slug string `json:"slug"`
	} `json:"results"`
}

type vidozenState struct {
	Src  string `json:"src"`
	Type string `json:"type"`
	Subs []struct {
		Label   string `json:"label"`
		Lang    string `json:"lang"`
		Src     string `json:"src"`
		Default bool   `json:"default"`
	} `json:"subs"`
}

type vidboltResolveResponse struct {
	Stream *struct {
		Sources []struct {
			URL     string `json:"url"`
			Kind    string `json:"kind"`
			Quality string `json:"quality"`
			Master  string `json:"master"`
		} `json:"sources"`
	} `json:"stream"`
}

// ResolveSource resolves a movie or episode by mapping its TMDB id to KissBae's
// slug, reading the watch page's server list, and resolving supported embeds
// directly to playable streams.
func (c *Client) ResolveSource(ctx context.Context, mediaID string, episode provider.Episode) ([]provider.MediaSource, error) {
	tmdbID, mediaType, season, epNum, err := parseCoords(mediaID, episode)
	if err != nil {
		return nil, err
	}
	isTV := mediaType == provider.MediaTypeTV
	if isTV && season > 1 {
		return nil, fmt.Errorf("kissbae: season %d unavailable: %w", season, provider.ErrNoSources)
	}

	slug, err := c.findSlug(ctx, tmdbID, mediaType)
	if err != nil {
		return nil, err
	}
	watchURL := c.siteBase + "/watch/" + slug
	if isTV {
		watchURL += "?ep=" + strconv.Itoa(epNum)
	}
	body, err := c.fetch(ctx, watchURL, map[string]string{
		"Accept": "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
	})
	if err != nil {
		return nil, fmt.Errorf("kissbae watch page: %w", err)
	}

	payload := string(body)
	payload = strings.ReplaceAll(payload, `\"`, `"`)
	payload = strings.ReplaceAll(payload, `\u0026`, "&")
	payload = strings.ReplaceAll(payload, `\/`, "/")
	if isTV {
		if match := reInitialEpisode.FindStringSubmatch(payload); len(match) == 2 {
			if got, _ := strconv.Atoi(match[1]); got != epNum {
				return nil, fmt.Errorf("kissbae: episode %d redirects to %d: %w", epNum, got, provider.ErrNoSources)
			}
		}
	}

	urls := embedURLs(payload)
	var all []provider.MediaSource
	seen := make(map[string]struct{})
	var lastErr error
	tried := false
	for _, embedURL := range urls {
		sources, ok, err := c.resolveEmbed(ctx, embedURL, tmdbID, mediaType, season, epNum)
		if !ok {
			continue
		}
		if err != nil {
			tried = true
			lastErr = err
			logging.Debug("kissbae embed failed", "host", embedHost(embedURL), "tmdb", tmdbID, "episode", epNum, "err", err)
			continue
		}
		if len(sources) == 0 {
			continue
		}
		logging.Debug("kissbae resolved embed", "host", embedHost(embedURL), "tmdb", tmdbID, "episode", epNum, "sources", len(sources))
		for _, source := range sources {
			key := source.TransportIdentity()
			if key == "" {
				continue
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			all = append(all, source)
		}
	}
	if len(all) > 0 {
		return all, nil
	}
	if tried && lastErr != nil {
		return nil, lastErr
	}
	if !strings.Contains(payload, `"embedUrl"`) && !strings.Contains(payload, `"servers":[]`) {
		return nil, fmt.Errorf("kissbae watch page: server list missing: %w", provider.ErrUpstreamChanged)
	}
	return nil, fmt.Errorf("kissbae: no supported servers: %w", provider.ErrNoSources)
}

// resolveEmbed dispatches one KissBae embed URL to its host-specific resolver.
func (c *Client) resolveEmbed(ctx context.Context, embedURL string, tmdbID int, mediaType string, season, epNum int) ([]provider.MediaSource, bool, error) {
	switch {
	case isHost(embedURL, "vidozen.xyz"):
		s, err := c.resolveVidozen(ctx, embedURL)
		return s, true, err
	case isHost(embedURL, "vidbolt.pro"):
		s, err := c.resolveVidbolt(ctx, embedURL, tmdbID, mediaType, season, epNum)
		return s, true, err
	case isHost(embedURL, "vidzen.fun"):
		s, err := c.resolveVidzen(ctx, embedURL, tmdbID, mediaType, season, epNum)
		return s, true, err
	case isHost(embedURL, "vidly.pro"):
		s, err := c.resolveVidly(ctx, embedURL, tmdbID, mediaType, season, epNum)
		return s, true, err
	case isHost(embedURL, "vidlux.xyz"):
		s, err := c.resolveVidlux(ctx, embedURL, tmdbID, mediaType, season, epNum)
		return s, true, err
	default:
		return nil, false, nil
	}
}

func embedHost(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// parseCoords normalizes the TMDB id, media type, and episode coordinates the
// service hands to a TMDB-keyed provider.
func parseCoords(mediaID string, episode provider.Episode) (int, string, int, int, error) {
	tmdbID := episode.TMDBID
	if tmdbID <= 0 {
		var err error
		tmdbID, err = strconv.Atoi(strings.TrimSpace(mediaID))
		if err != nil {
			return 0, "", 0, 0, fmt.Errorf("invalid tmdb media id %q: %w", mediaID, err)
		}
	}
	if tmdbID <= 0 {
		return 0, "", 0, 0, fmt.Errorf("invalid tmdb media id %q", mediaID)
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

// findSlug maps a TMDB id to KissBae's watch slug through the site's search
// API. KissBae's search matches title substrings, so a full TMDB title that
// differs slightly from the site's title is retried with trailing words
// trimmed until the result carrying the requested TMDB id appears.
func (c *Client) findSlug(ctx context.Context, tmdbID int, mediaType string) (string, error) {
	key := mediaType + ":" + strconv.Itoa(tmdbID)
	if slug, ok := c.slugCache.Get(key); ok {
		return slug, nil
	}
	title, err := c.base.FetchTitle(ctx, tmdbID, mediaType)
	if err != nil {
		return "", fmt.Errorf("kissbae title lookup: %w", err)
	}
	words := strings.Fields(title)
	suffix := "-" + strconv.Itoa(tmdbID)
	for n := len(words); n > 0; n-- {
		params := url.Values{}
		params.Set("q", strings.Join(words[:n], " "))
		target := c.siteBase + "/api/search?" + params.Encode()
		body, err := c.fetch(ctx, target, map[string]string{"Accept": "application/json"})
		if err != nil {
			return "", fmt.Errorf("kissbae search: %w", err)
		}
		var payload searchResponse
		if err := json.Unmarshal(body, &payload); err != nil {
			return "", provider.Wrap(providerID, "search", provider.KindUpstreamChanged, err)
		}
		for _, result := range payload.Results {
			slug := strings.TrimSpace(result.Slug)
			if strings.HasSuffix(slug, suffix) {
				c.slugCache.Set(key, slug)
				return slug, nil
			}
		}
	}
	return "", fmt.Errorf("kissbae: tmdb %d not indexed: %w", tmdbID, provider.ErrNoSources)
}

// resolveVidozen reads the signed HLS master and subtitle list embedded in the
// Vidozen player document.
func (c *Client) resolveVidozen(ctx context.Context, embedURL string) ([]provider.MediaSource, error) {
	body, err := c.fetch(ctx, embedURL, map[string]string{
		"Accept": "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
	})
	if err != nil {
		return nil, fmt.Errorf("kissbae vidozen embed: %w", err)
	}
	match := reVidozenState.FindSubmatch(body)
	if len(match) < 2 {
		return nil, fmt.Errorf("kissbae vidozen state: %w", provider.ErrUpstreamChanged)
	}
	var state vidozenState
	if err := json.Unmarshal(match[1], &state); err != nil {
		return nil, provider.Wrap(providerID, "vidozen state", provider.KindUpstreamChanged, err)
	}
	if !provider.IsDirectURL(state.Src) {
		return nil, fmt.Errorf("kissbae vidozen: missing stream url: %w", provider.ErrNoSources)
	}

	var subs []provider.SubtitleOption
	for _, sub := range state.Subs {
		if !provider.IsDirectURL(sub.Src) {
			continue
		}
		code := lang.Normalize(sub.Lang)
		if code == "" {
			code = lang.FromLabel(sub.Label)
		}
		if code == "" {
			code = "und"
		}
		subs = append(subs, provider.SubtitleOption{
			URL:      sub.Src,
			Language: code,
			Default:  sub.Default,
		})
	}

	source := provider.MediaSource{
		URL:       state.Src,
		Quality:   "Auto",
		Type:      kit.NormalizeSourceKind(state.Type + " " + state.Src),
		Backend:   "Vidozen",
		Subtitles: subs,
	}
	sources := provider.FilterDirectSources([]provider.MediaSource{source})
	if len(sources) == 0 {
		return nil, provider.ErrNoSources
	}
	return sources, nil
}

// resolveVidbolt exchanges the embed page's one-time token for the signed
// stream master and resolves its HLS subtitle playlists to direct VTT files.
func (c *Client) resolveVidbolt(ctx context.Context, embedURL string, tmdbID int, mediaType string, season, epNum int) ([]provider.MediaSource, error) {
	body, err := c.fetch(ctx, embedURL, map[string]string{
		"Accept":          "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
		"Accept-Language": "en-US,en;q=0.9",
		"Sec-Fetch-Dest":  "document",
		"Sec-Fetch-Mode":  "navigate",
		"Sec-Fetch-Site":  "none",
	})
	if err != nil {
		return nil, fmt.Errorf("kissbae vidbolt embed: %w", err)
	}
	match := reVidboltToken.FindSubmatch(body)
	if len(match) < 2 {
		return nil, fmt.Errorf("kissbae vidbolt token: %w", provider.ErrUpstreamChanged)
	}
	parsedEmbed, err := url.Parse(embedURL)
	if err != nil || parsedEmbed.Scheme == "" || parsedEmbed.Host == "" {
		return nil, fmt.Errorf("kissbae vidbolt embed url: %w", provider.ErrUpstreamChanged)
	}
	origin := parsedEmbed.Scheme + "://" + parsedEmbed.Host

	params := url.Values{}
	params.Set("id", strconv.Itoa(tmdbID))
	if mediaType == provider.MediaTypeTV {
		params.Set("type", "tv")
		params.Set("season", strconv.Itoa(season))
		params.Set("episode", strconv.Itoa(epNum))
	} else {
		params.Set("type", "movie")
	}
	target := origin + "/api/resolve?" + params.Encode()

	body, err = c.fetch(ctx, target, map[string]string{
		"x-vb-token":     string(match[1]),
		"Referer":        embedURL,
		"Origin":         origin,
		"Accept":         "application/json",
		"Sec-Fetch-Site": "same-origin",
		"Sec-Fetch-Mode": "cors",
		"Sec-Fetch-Dest": "empty",
		"Sec-Ch-Ua":      vidboltSecChUA,
	})
	if err != nil {
		return nil, fmt.Errorf("kissbae vidbolt resolve: %w", err)
	}
	var payload vidboltResolveResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, provider.Wrap(providerID, "vidbolt resolve", provider.KindUpstreamChanged, err)
	}
	if payload.Stream == nil || len(payload.Stream.Sources) == 0 {
		return nil, fmt.Errorf("kissbae vidbolt: stream unavailable: %w", provider.ErrNoSources)
	}

	var sources []provider.MediaSource
	for _, lane := range payload.Stream.Sources {
		if !provider.IsDirectURL(lane.URL) {
			continue
		}
		quality := strings.TrimSpace(lane.Quality)
		height := 0
		if quality != "" && !kit.IsAdaptiveQuality(quality) {
			height = kit.QualityHeight(quality)
		}
		if quality == "" || kit.IsAdaptiveQuality(quality) {
			quality = "Auto"
		}
		source := provider.MediaSource{
			URL:            lane.URL,
			Quality:        quality,
			Height:         height,
			Type:           kit.NormalizeSourceKind(lane.Kind + " " + lane.URL),
			Backend:        "VidBolt",
			Referer:        origin + "/",
			SuppressOrigin: true,
		}
		source.Subtitles = c.resolveVidboltSubtitles(ctx, lane.URL, lane.Master, origin)
		sources = append(sources, source)
	}
	sources = provider.FilterDirectSources(sources)
	if len(sources) == 0 {
		return nil, provider.ErrNoSources
	}
	return sources, nil
}

// resolveVidboltSubtitles follows the master playlist's subtitle renditions
// (which are one-segment HLS playlists) to their direct WebVTT files.
func (c *Client) resolveVidboltSubtitles(ctx context.Context, masterURL, master, origin string) []provider.SubtitleOption {
	if master == "" {
		return nil
	}
	base, err := url.Parse(masterURL)
	if err != nil {
		return nil
	}
	type track struct {
		playlist string
		code     string
		def      bool
	}
	var tracks []track
	for _, line := range strings.Split(master, "\n") {
		if !strings.HasPrefix(line, "#EXT-X-MEDIA:") || !strings.Contains(line, "TYPE=SUBTITLES") {
			continue
		}
		attrs := hlsAttributes(line)
		uri := strings.TrimSpace(attrs["URI"])
		if uri == "" {
			continue
		}
		ref, err := url.Parse(uri)
		if err != nil {
			continue
		}
		code := lang.Normalize(attrs["LANGUAGE"])
		if code == "" {
			code = lang.FromLabel(attrs["NAME"])
		}
		def := code == "en" && !strings.Contains(attrs["NAME"], "[CC]")
		tracks = append(tracks, track{
			playlist: base.ResolveReference(ref).String(),
			code:     code,
			def:      def,
		})
	}
	if len(tracks) == 0 {
		return nil
	}

	headers := map[string]string{"Referer": origin + "/", "Accept": "*/*"}
	subs := make([]provider.SubtitleOption, len(tracks))
	var wg sync.WaitGroup
	for i, tr := range tracks {
		wg.Add(1)
		go func(i int, tr track) {
			defer wg.Done()
			body, err := c.fetch(ctx, tr.playlist, headers)
			if err != nil {
				return
			}
			vttURL := firstHLSSegment(string(body))
			if !provider.IsDirectURL(vttURL) {
				return
			}
			code := tr.code
			if code == "" {
				code = "und"
			}
			subs[i] = provider.SubtitleOption{
				URL:      vttURL,
				Language: code,
				Default:  tr.def,
				Referer:  origin + "/",
			}
		}(i, tr)
	}
	wg.Wait()

	out := subs[:0]
	for _, sub := range subs {
		if sub.URL != "" {
			out = append(out, sub)
		}
	}
	return out
}

// hlsAttributes extracts quoted KEY="value" attributes from one HLS tag line.
func hlsAttributes(line string) map[string]string {
	attrs := make(map[string]string)
	for _, match := range reHLSAttribute.FindAllStringSubmatch(line, -1) {
		if len(match) == 3 {
			attrs[match[1]] = match[2]
		}
	}
	return attrs
}

// firstHLSSegment returns the first media URI in a media playlist.
func firstHLSSegment(playlist string) string {
	for _, line := range strings.Split(playlist, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		return line
	}
	return ""
}

// fetch performs a GET against one upstream with the shared browser UA and
// maps non-200 responses into the provider error taxonomy.
func (c *Client) fetch(ctx context.Context, target string, headers map[string]string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", config.DesktopUserAgent)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusForbidden {
			return nil, provider.Wrap(providerID, "request", provider.KindBlocked,
				&provider.HTTPError{Code: resp.StatusCode, URL: target})
		}
		if resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%s: %w", target, provider.ErrNotFound)
		}
		return nil, &provider.HTTPError{Code: resp.StatusCode, URL: target}
	}
	body, err := httpclient.ReadCapped(resp)
	if err != nil {
		return nil, err
	}
	return body, nil
}

// embedURLs returns the de-duplicated embed addresses in page order.
func embedURLs(payload string) []string {
	seen := make(map[string]struct{})
	var urls []string
	for _, match := range reEmbedURL.FindAllStringSubmatch(payload, -1) {
		if len(match) != 2 {
			continue
		}
		raw := strings.TrimSpace(match[1])
		if raw == "" {
			continue
		}
		if _, ok := seen[raw]; ok {
			continue
		}
		seen[raw] = struct{}{}
		urls = append(urls, raw)
	}
	return urls
}

// isHost reports whether raw is an HTTP URL on host or one of its subdomains.
func isHost(raw, host string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	got := strings.ToLower(u.Hostname())
	return got == host || strings.HasSuffix(got, "."+host)
}

type vidzenSourcesResponse struct {
	Sources []struct {
		URL     string `json:"url"`
		RawURL  string `json:"rawUrl"`
		Type    string `json:"type"`
		Quality string `json:"quality"`
		Server  string `json:"server"`
		Dub     string `json:"dub"`
		Label   string `json:"label"`
	} `json:"sources"`
	Subtitles []struct {
		URL      string `json:"url"`
		File     string `json:"file"`
		Label    string `json:"label"`
		Language string `json:"language"`
		Lang     string `json:"lang"`
	} `json:"subtitles"`
}

// resolveVidzen reads the page API token and asks VidZen's sources endpoint
// for direct streams. It prefers raw direct URLs and keeps subtitle tracks.
func (c *Client) resolveVidzen(ctx context.Context, embedURL string, tmdbID int, mediaType string, season, epNum int) ([]provider.MediaSource, error) {
	body, err := c.fetch(ctx, embedURL, map[string]string{
		"Accept":  "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
		"Referer": c.siteBase + "/",
	})
	if err != nil {
		return nil, fmt.Errorf("kissbae vidzen embed: %w", err)
	}
	match := reVidzenToken.FindSubmatch(body)
	if len(match) < 2 {
		return nil, fmt.Errorf("kissbae vidzen token: %w", provider.ErrUpstreamChanged)
	}
	token := string(match[1])
	parsed, err := url.Parse(embedURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, fmt.Errorf("kissbae vidzen embed url: %w", provider.ErrUpstreamChanged)
	}
	origin := parsed.Scheme + "://" + parsed.Host
	kind := "movie"
	if mediaType == provider.MediaTypeTV {
		kind = "tv"
	}
	// Order favors servers observed to return direct rawUrl HLS/MP4.
	servers := []string{"proxima", "earth", "hyperion", "mercury", "venus", "pluto", "saturn", "uranus", "mars", "neptune", "nebula", "jupiter"}
	seen := make(map[string]struct{})
	seenSubs := make(map[string]struct{})
	var sources []provider.MediaSource
	var subs []provider.SubtitleOption
	for _, server := range servers {
		params := url.Values{}
		params.Set("type", kind)
		params.Set("id", strconv.Itoa(tmdbID))
		params.Set("server", server)
		params.Set("token", token)
		if kind == "tv" {
			params.Set("season", strconv.Itoa(season))
			params.Set("episode", strconv.Itoa(epNum))
		}
		target := origin + "/api/sources?" + params.Encode()
		resp, err := c.fetch(ctx, target, map[string]string{
			"Accept":  "application/json",
			"Referer": embedURL,
		})
		if err != nil {
			continue
		}
		var payload vidzenSourcesResponse
		if err := json.Unmarshal(resp, &payload); err != nil {
			continue
		}
		for _, s := range payload.Sources {
			raw := strings.TrimSpace(s.RawURL)
			if !provider.IsDirectURL(raw) {
				raw = strings.TrimSpace(s.URL)
				if strings.HasPrefix(raw, "/") {
					raw = origin + raw
				}
			}
			if !provider.IsDirectURL(raw) {
				continue
			}
			key := raw + "|" + strings.TrimSpace(s.Dub)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			quality := strings.TrimSpace(s.Quality)
			height := 0
			if quality != "" && !kit.IsAdaptiveQuality(quality) {
				height = kit.QualityHeight(quality)
			}
			if quality == "" || kit.IsAdaptiveQuality(quality) {
				quality = "Auto"
			}
			label := strings.TrimSpace(s.Dub)
			if label == "" {
				label = strings.TrimSpace(s.Label)
			}
			name := "VidZen"
			if label != "" {
				name += " " + label
			}
			sources = append(sources, provider.MediaSource{
				URL:     raw,
				Quality: quality,
				Height:  height,
				Type:    kit.NormalizeSourceKind(s.Type + " " + raw),
				Backend: name,
			})
		}
		for _, sub := range vidzenSubtitles(payload.Subtitles) {
			if _, dup := seenSubs[sub.URL+"|"+sub.Language]; dup {
				continue
			}
			seenSubs[sub.URL+"|"+sub.Language] = struct{}{}
			subs = append(subs, sub)
		}
	}
	if len(sources) == 0 {
		return nil, fmt.Errorf("kissbae vidzen: no streams: %w", provider.ErrNoSources)
	}
	sources = provider.FilterDirectSources(sources)
	sort.SliceStable(sources, func(i, j int) bool { return sources[i].Height > sources[j].Height })
	if len(subs) > 0 {
		for i := range sources {
			sources[i].Subtitles = append([]provider.SubtitleOption(nil), subs...)
		}
	}
	if len(sources) == 0 {
		return nil, provider.ErrNoSources
	}
	return sources, nil
}

func vidzenSubtitles(items []struct {
	URL      string `json:"url"`
	File     string `json:"file"`
	Label    string `json:"label"`
	Language string `json:"language"`
	Lang     string `json:"lang"`
}) []provider.SubtitleOption {
	var out []provider.SubtitleOption
	for _, sub := range items {
		u := strings.TrimSpace(sub.URL)
		if u == "" {
			u = strings.TrimSpace(sub.File)
		}
		if !provider.IsDirectURL(u) {
			continue
		}
		code := lang.Normalize(sub.Language)
		if code == "" {
			code = lang.Normalize(sub.Lang)
		}
		if code == "" {
			code = lang.FromLabel(sub.Label)
		}
		if code == "" {
			code = "und"
		}
		out = append(out, provider.SubtitleOption{URL: u, Language: code})
	}
	return out
}

type vidlyPayload struct {
	Provider struct {
		ID string `json:"id"`
	} `json:"provider"`
	Streams []struct {
		URL      string `json:"url"`
		Type     string `json:"type"`
		Quality  string `json:"quality"`
		Language string `json:"language"`
		Label    string `json:"label"`
	} `json:"streams"`
	Subtitles []struct {
		URL   string `json:"url"`
		Lang  string `json:"lang"`
		Label string `json:"label"`
	} `json:"subtitles"`
}

// resolveVidly reads the per-request page token, decrypts Vidly's /api/sources
// response, and returns direct HLS/MP4 streams.
func (c *Client) resolveVidly(ctx context.Context, embedURL string, tmdbID int, mediaType string, season, epNum int) ([]provider.MediaSource, error) {
	body, err := c.fetch(ctx, embedURL, map[string]string{
		"Accept":  "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
		"Referer": c.siteBase + "/",
	})
	if err != nil {
		return nil, fmt.Errorf("kissbae vidly embed: %w", err)
	}
	match := reVidlyToken.FindSubmatch(body)
	if len(match) < 2 {
		return nil, fmt.Errorf("kissbae vidly token: %w", provider.ErrUpstreamChanged)
	}
	parsed, err := url.Parse(embedURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, fmt.Errorf("kissbae vidly embed url: %w", provider.ErrUpstreamChanged)
	}
	origin := parsed.Scheme + "://" + parsed.Host
	kind := "movie"
	if mediaType == provider.MediaTypeTV {
		kind = "tv"
	}
	params := url.Values{}
	params.Set("kind", kind)
	params.Set("provider", "")
	params.Set("t", string(match[1]))
	params.Set("tmdb", strconv.Itoa(tmdbID))
	if kind == "tv" {
		params.Set("s", strconv.Itoa(season))
		params.Set("e", strconv.Itoa(epNum))
	}
	resp, err := c.fetch(ctx, origin+"/api/sources?"+params.Encode(), map[string]string{
		"Accept":  "*/*",
		"Referer": embedURL,
	})
	if err != nil {
		return nil, fmt.Errorf("kissbae vidly sources: %w", err)
	}
	plain, err := decryptVidly(string(resp))
	if err != nil {
		return nil, provider.Wrap(providerID, "vidly decrypt", provider.KindUpstreamChanged, err)
	}
	var payload vidlyPayload
	if err := json.Unmarshal(plain, &payload); err != nil {
		return nil, provider.Wrap(providerID, "vidly payload", provider.KindUpstreamChanged, err)
	}
	var sources []provider.MediaSource
	for _, s := range payload.Streams {
		raw := strings.TrimSpace(s.URL)
		if !provider.IsDirectURL(raw) {
			continue
		}
		quality := strings.TrimSpace(s.Quality)
		height := 0
		if quality != "" && !kit.IsAdaptiveQuality(quality) {
			height = kit.QualityHeight(quality)
		}
		if quality == "" || kit.IsAdaptiveQuality(quality) {
			quality = "Auto"
		}
		name := "VidLy"
		if payload.Provider.ID != "" {
			name += " " + payload.Provider.ID
		}
		if strings.TrimSpace(s.Language) != "" {
			name += " " + strings.TrimSpace(s.Language)
		}
		sources = append(sources, provider.MediaSource{
			URL:     raw,
			Quality: quality,
			Height:  height,
			Type:    kit.NormalizeSourceKind(s.Type + " " + raw),
			Backend: name,
		})
	}
	sources = provider.FilterDirectSources(sources)
	sort.SliceStable(sources, func(i, j int) bool { return sources[i].Height > sources[j].Height })
	if len(sources) == 0 {
		return nil, fmt.Errorf("kissbae vidly: no streams: %w", provider.ErrNoSources)
	}
	return sources, nil
}

// decryptVidly decodes Vidly's v1.<base64url> payload using the static key
// schedule mirrored from the player bundle.
func decryptVidly(payload string) ([]byte, error) {
	const prefix = "v1."
	if !strings.HasPrefix(payload, prefix) {
		return nil, fmt.Errorf("bad payload prefix")
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload[len(prefix):])
	if err != nil {
		// Some variants may use padded base64url.
		raw, err = base64.URLEncoding.DecodeString(payload[len(prefix):])
		if err != nil {
			return nil, err
		}
	}
	if len(raw) < 13 {
		return nil, fmt.Errorf("payload too short")
	}
	nonce := raw[:12]
	data := append([]byte(nil), raw[12:]...)
	key := []byte("vY7#qL2!mZ9@wK4$")

	var state [4]uint32
	for n := uint32(0); n < 4; n++ {
		s := uint32(0x811c9dc5) ^ (uint32(0x9e3779b9) * n)
		for i := 0; i < len(key); i++ {
			s = (s ^ uint32(key[i])) * 0x1000193
		}
		for i := 0; i < len(nonce); i++ {
			s = (s ^ uint32(nonce[i])) * 0x1000193
		}
		state[n] = s
	}
	var stream uint32
	for i := 0; i < len(data); i++ {
		if i&3 == 0 {
			e := state[0] + state[1]
			state[0] = state[1] ^ (state[1] >> 9)
			state[1] = state[2] + (state[2] << 3)
			state[3]++
			e += state[3]
			state[2] = (state[2]<<21 | state[2]>>11) + e
			stream = e
		}
		data[i] ^= byte((stream >> uint((i&3)*8)) & 0xff)
	}
	return data, nil
}

type vidluxResponse struct {
	Encrypted bool            `json:"encrypted"`
	Data      string          `json:"data"`
	Error     string          `json:"error"`
	Server    string          `json:"server"`
	Streams   []vidluxStream  `json:"streams"`
	Captions  []vidluxCaption `json:"captions"`
}

type vidluxStream struct {
	File    string            `json:"file"`
	Type    string            `json:"type"`
	Quality string            `json:"quality"`
	Title   string            `json:"title"`
	Headers map[string]string `json:"headers"`
}

type vidluxCaption struct {
	Label    string `json:"label"`
	Language string `json:"language"`
	File     string `json:"file"`
	URL      string `json:"url"`
}

// resolveVidlux reads the page request token, calls the extract API, decrypts
// encrypted payloads, and returns direct/proxied stream URLs.
func (c *Client) resolveVidlux(ctx context.Context, embedURL string, tmdbID int, mediaType string, season, epNum int) ([]provider.MediaSource, error) {
	body, err := c.fetch(ctx, embedURL, map[string]string{
		"Accept":  "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
		"Referer": c.siteBase + "/",
	})
	if err != nil {
		return nil, fmt.Errorf("kissbae vidlux embed: %w", err)
	}
	match := reVidLuxToken.FindSubmatch(body)
	token := ""
	if len(match) >= 2 {
		token = string(match[1])
	}
	parsed, err := url.Parse(embedURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, fmt.Errorf("kissbae vidlux embed url: %w", provider.ErrUpstreamChanged)
	}
	origin := parsed.Scheme + "://" + parsed.Host
	kind := "movie"
	if mediaType == provider.MediaTypeTV {
		kind = "tv"
	}
	servers := []string{"nebula", "astra", "spider", "dragon", "quasar", "vidfast", "star", "bolt", "quilox", "vidrock", "dubai", "magic", "vixsrc"}
	var all []provider.MediaSource
	seen := make(map[string]struct{})
	for _, server := range servers {
		params := url.Values{}
		params.Set("id", strconv.Itoa(tmdbID))
		params.Set("type", kind)
		if kind == "tv" {
			params.Set("season", strconv.Itoa(season))
			params.Set("episode", strconv.Itoa(epNum))
		}
		if token != "" {
			params.Set("_t", token)
		}
		target := origin + "/api/extract/" + server + "?" + params.Encode()
		resp, err := c.fetch(ctx, target, map[string]string{
			"Accept":  "application/json",
			"Referer": embedURL,
		})
		if err != nil {
			continue
		}
		var payload vidluxResponse
		if err := json.Unmarshal(resp, &payload); err != nil {
			continue
		}
		if payload.Encrypted && strings.TrimSpace(payload.Data) != "" {
			plain, err := decryptVidlux(payload.Data)
			if err != nil {
				continue
			}
			if err := json.Unmarshal(plain, &payload); err != nil {
				continue
			}
		}
		for _, source := range vidluxSources(payload, origin) {
			key := source.TransportIdentity()
			if key == "" {
				continue
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			all = append(all, source)
		}
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("kissbae vidlux: no streams: %w", provider.ErrNoSources)
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].Height > all[j].Height })
	return all, nil
}

func vidluxSources(payload vidluxResponse, origin string) []provider.MediaSource {
	var subs []provider.SubtitleOption
	for _, sub := range payload.Captions {
		u := strings.TrimSpace(sub.File)
		if u == "" {
			u = strings.TrimSpace(sub.URL)
		}
		if strings.HasPrefix(u, "/") {
			u = origin + u
		}
		if !provider.IsDirectURL(u) {
			continue
		}
		code := lang.Normalize(sub.Language)
		if code == "" {
			code = lang.FromLabel(sub.Label)
		}
		if code == "" {
			code = "und"
		}
		subs = append(subs, provider.SubtitleOption{URL: u, Language: code})
	}
	var sources []provider.MediaSource
	for _, s := range payload.Streams {
		raw := strings.TrimSpace(s.File)
		if strings.HasPrefix(raw, "/") {
			raw = origin + raw
		}
		if !provider.IsDirectURL(raw) {
			continue
		}
		quality := strings.TrimSpace(s.Quality)
		height := 0
		if quality != "" && !kit.IsAdaptiveQuality(quality) {
			height = kit.QualityHeight(quality)
		}
		if quality == "" || kit.IsAdaptiveQuality(quality) {
			quality = "Auto"
		}
		name := "VidLux"
		if payload.Server != "" {
			name += " " + payload.Server
		} else if strings.TrimSpace(s.Title) != "" {
			name += " " + strings.TrimSpace(s.Title)
		}
		source := provider.MediaSource{
			URL:       raw,
			Quality:   quality,
			Height:    height,
			Type:      kit.NormalizeSourceKind(s.Type + " " + raw),
			Backend:   name,
			Subtitles: append([]provider.SubtitleOption(nil), subs...),
		}
		sources = append(sources, source)
	}
	sources = provider.FilterDirectSources(sources)
	sort.SliceStable(sources, func(i, j int) bool { return sources[i].Height > sources[j].Height })
	return sources
}

// decryptVidlux decrypts VidLux's AES-256-GCM stream payload.
func decryptVidlux(data string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(data)
		if err != nil {
			return nil, err
		}
	}
	if len(raw) < 28 {
		return nil, fmt.Errorf("payload too short")
	}
	sum := sha256.Sum256([]byte("vidlux-stream-encryption-2026-secure-key"))
	block, err := aes.NewCipher(sum[:])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := raw[:12]
	ciphertext := raw[12:]
	plain, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, err
	}
	return plain, nil
}
