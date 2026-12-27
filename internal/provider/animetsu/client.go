// Package animetsu implements provider.Provider for Animetsu
// (https://animetsu.me), an AniList-keyed anime streaming catalog.
//
// Search, episode listings, and stream resolution ride Animetsu's public
// v2 API. Playback resolves each advertised server through the same
// /oppai endpoint the site uses, unwrapping Animetsu's asset proxy so mpv
// receives direct CDN stream and subtitle URLs.
package animetsu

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
	"kari/internal/httpclient"
	"kari/internal/lang"
	"kari/internal/logging"
	"kari/internal/provider"
	"kari/internal/provider/kit"
)

const (
	// providerID is the stable registry identifier.
	providerID = "animetsu"
	// apiPrefix is the common path prefix for the Anime catalog API.
	apiPrefix = "/v2/api/anime"
)

var (
	_ provider.Provider         = (*Client)(nil)
	_ provider.EpisodeSource    = (*Client)(nil)
	_ provider.Presenter        = (*Client)(nil)
	_ provider.FeatureSource    = (*Client)(nil)
	_ provider.MovieEpisodeFlow = (*Client)(nil)
)

// Client implements provider.Provider for Animetsu.
type Client struct {
	http    *http.Client
	apiBase string
}

// NewClient constructs the Animetsu provider against production.
func NewClient() (*Client, error) {
	return NewClientWithBase(config.AnimetsuAPIBase)
}

// NewClientWithBase constructs the Animetsu provider against a custom API
// base. Tests point it at an httptest server.
func NewClientWithBase(base string) (*Client, error) {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return nil, fmt.Errorf("animetsu: empty API base")
	}
	return &Client{
		http:    httpclient.NewWithUserAgent(config.DesktopUserAgent),
		apiBase: base,
	}, nil
}

// Name implements provider.Provider with the stable identifier.
func (c *Client) Name() string { return providerID }

// Alias implements provider.Presenter with the display name.
func (c *Client) Alias() string { return "Animetsu" }

// Modes implements provider.Provider, registering Animetsu for anime.
func (c *Client) Modes() []provider.Mode {
	return []provider.Mode{{Name: provider.ModeAnime, Priority: 2}}
}

// RequiresEpisodeListForMovies implements provider.MovieEpisodeFlow. Anime
// movies resolve through the same episode listing and handle flow as series.
func (c *Client) RequiresEpisodeListForMovies() bool { return true }

// Features implements provider.FeatureSource.
func (c *Client) Features(mode provider.ContentType) provider.Features {
	if mode != provider.ModeAnime {
		return provider.Features{}
	}
	return provider.Features{AudioSelection: true}
}

// Search queries Animetsu's AniList-backed catalog. Result IDs stay
// AniList-keyed so cross-provider resolution keeps working.
func (c *Client) Search(ctx context.Context, query string, mode provider.ContentType) ([]provider.SearchResult, error) {
	if mode != provider.ModeAnime {
		return nil, fmt.Errorf("animetsu search: unsupported mode %q", mode)
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("animetsu search: empty query")
	}
	logging.Debug("search start", "provider", c.Name(), "query", query, "mode", mode)

	target := c.apiURL("/search") + "?query=" + url.QueryEscape(query)
	var payload searchResponse
	if err := c.getJSON(ctx, target, &payload); err != nil {
		return nil, fmt.Errorf("animetsu search: %w", err)
	}

	results := make([]provider.SearchResult, 0, len(payload.Results))
	for _, item := range payload.Results {
		if item.AniListID <= 0 {
			continue
		}
		title := item.Title.label()
		if title == "" {
			continue
		}
		year := item.Year
		if year <= 0 {
			year = item.SeasonYear
		}
		mediaType := provider.MediaTypeAnime
		if strings.EqualFold(strings.TrimSpace(item.Format), "MOVIE") {
			mediaType = provider.MediaTypeMovie
		}
		result := provider.SearchResult{
			Title:     title,
			ID:        strconv.Itoa(item.AniListID),
			Type:      mode,
			MediaType: mediaType,
			AniListID: item.AniListID,
			MALID:     item.MALID,
			CoverURL:  item.coverURL(),
			Overview:  strings.TrimSpace(item.Overview),
			Genres:    item.Genres,
		}
		if year > 0 {
			result.Year = strconv.Itoa(year)
		}
		results = append(results, result)
	}
	if len(results) == 0 {
		return nil, provider.ErrNoResults
	}
	logging.Debug("search done", "provider", c.Name(), "query", query, "results", len(results))
	return results, nil
}

// FetchEpisodes lists a title's episodes, emitting one row per audio track
// the catalog declares.
func (c *Client) FetchEpisodes(ctx context.Context, series provider.SearchResult) ([]provider.Episode, error) {
	id := strconv.Itoa(series.AniListID)
	if series.AniListID <= 0 {
		id = strings.TrimSpace(series.ID)
	}
	if id == "" {
		return nil, fmt.Errorf("animetsu episodes: missing series id")
	}
	logging.Debug("fetch episodes start", "provider", c.Name(), "mediaID", id)

	target := c.apiURL("/eps/" + url.PathEscape(id) + "?compact=1&rev=80")
	var payload []episodeEntry
	if err := c.getJSON(ctx, target, &payload); err != nil {
		return nil, fmt.Errorf("animetsu episodes: %w", err)
	}
	if len(payload) == 0 {
		return nil, provider.ErrNoEpisodes
	}

	season := kit.ParseSeason(series.Title)
	if season <= 0 {
		season = 1
	}
	out := make([]provider.Episode, 0, len(payload)*2)
	for _, entry := range payload {
		number := entry.Number
		if number <= 0 {
			continue
		}
		title := strings.TrimSpace(entry.Name)
		if title == "" {
			title = fmt.Sprintf("Episode %d", number)
		}
		tracks := entry.audioTracks()
		for _, audio := range tracks {
			out = append(out, provider.Episode{
				Title:   title,
				ID:      fmt.Sprintf("watch/%s/%s/%s/%d", providerID, id, audio, number),
				Episode: number,
				Season:  season,
				Audio:   audio,
				Filler:  entry.Filler,
			})
		}
	}
	if len(out) == 0 {
		return nil, provider.ErrNoEpisodes
	}
	logging.Debug("fetch episodes done", "provider", c.Name(), "mediaID", id, "count", len(out))
	return out, nil
}

// ResolveSource resolves every server Animetsu advertises for the episode and
// returns their directly playable streams.
func (c *Client) ResolveSource(ctx context.Context, mediaID string, episode provider.Episode) ([]provider.MediaSource, error) {
	handle := kit.ParseHandle(mediaID, episode.ID, episode.Audio, episode.Episode, providerID)
	if !handle.Valid() {
		return nil, fmt.Errorf("animetsu resolve: invalid episode parameters")
	}
	category := strings.ToLower(strings.TrimSpace(handle.Category))
	if category != provider.AudioDub {
		category = provider.AudioSub
	}
	logging.Debug("resolve start", "provider", c.Name(), "anilistID", handle.AniListID, "episode", handle.Number, "audio", category)

	servers, err := c.fetchServers(ctx, handle.AniListID, handle.Number)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		logging.Debug("server listing failed; falling back to default", "provider", c.Name(), "err", err)
	}
	if len(servers) == 0 {
		servers = []serverItem{{ID: "default"}}
	}

	results := make([][]provider.MediaSource, len(servers))
	errs := make([]error, len(servers))
	audioMissing := make([]bool, len(servers))
	var wg sync.WaitGroup
	for i, server := range servers {
		wg.Add(1)
		go func(i int, server serverItem) {
			defer wg.Done()
			results[i], audioMissing[i], errs[i] = c.resolveServer(ctx, handle.AniListID, handle.Number, server, category)
		}(i, server)
	}
	wg.Wait()

	var all []provider.MediaSource
	var lastErr error
	missing := false
	for i := range servers {
		if errs[i] != nil {
			lastErr = errs[i]
			logging.Debug("server resolution failed", "provider", c.Name(), "server", servers[i].ID, "err", errs[i])
		}
		missing = missing || audioMissing[i]
		all = append(all, results[i]...)
	}
	if len(all) > 0 {
		all = provider.FilterDirectSources(kit.DedupeSources(all))
	}
	if len(all) > 0 {
		logging.Debug("resolve done", "provider", c.Name(), "anilistID", handle.AniListID, "episode", handle.Number, "count", len(all))
		return all, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if category == provider.AudioDub && missing {
		return nil, fmt.Errorf("animetsu resolve: no dub source: %w", provider.ErrAudioUnavailable)
	}
	if lastErr != nil {
		return nil, fmt.Errorf("animetsu resolve: %w", lastErr)
	}
	return nil, provider.ErrNoSources
}

// fetchServers lists the servers Animetsu advertises for one episode in
// upstream priority order.
func (c *Client) fetchServers(ctx context.Context, anilistID string, number int) ([]serverItem, error) {
	target := fmt.Sprintf("%s/servers/%s/%d", c.apiURL(""), url.PathEscape(anilistID), number)
	var servers []serverItem
	if err := c.getJSON(ctx, target, &servers); err != nil {
		return nil, fmt.Errorf("fetch servers: %w", err)
	}
	return servers, nil
}

// resolveServer resolves one upstream server lane into media sources.
func (c *Client) resolveServer(
	ctx context.Context,
	anilistID string,
	number int,
	server serverItem,
	category string,
) ([]provider.MediaSource, bool, error) {
	if strings.TrimSpace(server.ID) == "" {
		server.ID = "default"
	}
	endpoint := fmt.Sprintf(
		"%s/oppai/%s/%d?server=%s&source_type=%s",
		c.apiURL(""),
		url.PathEscape(anilistID),
		number,
		url.QueryEscape(server.ID),
		url.QueryEscape(category),
	)
	var payload oppaiResponse
	if err := c.getJSON(ctx, endpoint, &payload); err != nil {
		return nil, false, err
	}
	if payload.Error != "" {
		missing := category == provider.AudioDub && strings.Contains(strings.ToLower(payload.Error), "dub")
		return nil, missing, fmt.Errorf("server %s: %s", server.ID, payload.Error)
	}
	if len(payload.Sources) == 0 {
		return nil, category == provider.AudioDub, provider.ErrNoSources
	}

	referer := strings.TrimSpace(payload.Headers.Referer)
	if referer == "" {
		referer = config.AnimetsuReferer
	}
	subs := subtitleOptions(payload.Subtitles, referer, c.directURL)
	skip := buildSkipTimes(&payload)
	serverID := strings.TrimSpace(payload.Server)
	if serverID == "" {
		serverID = server.ID
	}
	track := provider.TrackSub
	if category == provider.AudioDub {
		track = provider.TrackDub
	}
	subType := ""
	if strings.Contains(strings.ToLower(server.Tip), "hard sub") {
		subType = provider.SubTypeHard
	} else if len(subs) > 0 {
		subType = provider.SubTypeSoft
	}

	sources := make([]provider.MediaSource, 0, len(payload.Sources))
	for _, item := range payload.Sources {
		rawURL := c.directURL(item.URL)
		if rawURL == "" {
			continue
		}
		typ := streamType(item.Type, rawURL)
		if typ == "" {
			continue
		}
		quality := kit.QualityLabel(item.Quality, typ)
		sources = append(sources, provider.MediaSource{
			URL:       rawURL,
			Quality:   quality,
			Backend:   serverID,
			Referer:   referer,
			Type:      typ,
			UserAgent: config.DesktopUserAgent,
			Audio:     provider.AudioInfo{Track: track},
			SubType:   subType,
			Subtitles: subs,
			SkipTimes: skip,
		})
	}
	if len(sources) == 0 {
		return nil, category == provider.AudioDub, provider.ErrNoSources
	}
	return sources, false, nil
}

// apiURL builds an Anime API endpoint URL under the configured base.
func (c *Client) apiURL(path string) string {
	return c.apiBase + apiPrefix + path
}

// directURL unwraps Animetsu's /proxy asset wrapper so mpv receives the
// upstream CDN address directly.
func (c *Client) directURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "/") {
		raw = c.apiBase + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if strings.TrimRight(u.Path, "/") == "/proxy" {
		if target := strings.TrimSpace(u.Query().Get("url")); target != "" {
			return target
		}
	}
	return raw
}

// getJSON performs a GET request and decodes a JSON response into out.
func (c *Client) getJSON(ctx context.Context, target string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Referer", config.AnimetsuReferer)
	req.Header.Set("Origin", strings.TrimRight(config.AnimetsuReferer, "/"))
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("fetch %s: %w", redactURL(target), err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return provider.ErrNotFound
	case http.StatusForbidden:
		return provider.ErrBlocked
	case http.StatusTooManyRequests:
		return provider.ErrRateLimited
	default:
		return &provider.HTTPError{Code: resp.StatusCode, URL: redactURL(target)}
	}
	body, err := httpclient.ReadCapped(resp)
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

// redactURL strips query strings so search terms and signed tokens stay out
// of error messages and logs.
func redactURL(raw string) string {
	if i := strings.IndexByte(raw, '?'); i >= 0 {
		return raw[:i]
	}
	return raw
}

// subtitleOptions maps upstream subtitle tracks to shared options and
// resolves proxied asset URLs to their upstream form.
func subtitleOptions(tracks []oppaiSubtitle, referer string, resolve func(string) string) []provider.SubtitleOption {
	out := make([]provider.SubtitleOption, 0, len(tracks))
	seen := make(map[string]struct{}, len(tracks))
	for _, track := range tracks {
		rawURL := resolve(track.URL)
		if rawURL == "" {
			continue
		}
		if _, dup := seen[rawURL]; dup {
			continue
		}
		seen[rawURL] = struct{}{}
		tag := lang.FromCodeOrLabel(strings.TrimSpace(track.Lang), strings.TrimSpace(track.Label))
		if tag == "" {
			tag = "und"
		}
		out = append(out, provider.SubtitleOption{
			URL:      rawURL,
			Language: tag,
			Default:  track.Default,
			Referer:  referer,
		})
	}
	return out
}

// buildSkipTimes maps Animetsu's intro/outro markers to shared skip bounds.
func buildSkipTimes(payload *oppaiResponse) *provider.SkipTimes {
	intro, outro := payload.Intro, payload.Outro
	if payload.Skips != nil {
		if payload.Skips.Intro != nil {
			intro = payload.Skips.Intro
		}
		if payload.Skips.Outro != nil {
			outro = payload.Skips.Outro
		}
	}
	if intro == nil && outro == nil {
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
	if validSegment(intro) {
		bounds.OpStart, bounds.OpEnd = intro.Start, intro.End
	}
	if validSegment(outro) {
		bounds.EdStart, bounds.EdEnd = outro.Start, outro.End
	}
	if !bounds.HasSegments() {
		return nil
	}
	return bounds
}

// validSegment reports whether a skip marker spans a usable interval.
func validSegment(segment *skipSegment) bool {
	return segment != nil && segment.Start >= 0 && segment.End > segment.Start
}

// streamType classifies an upstream source declaration for the player layer.
func streamType(rawType, rawURL string) string {
	typ := strings.ToLower(strings.TrimSpace(rawType))
	lowerURL := strings.ToLower(rawURL)
	switch {
	case strings.Contains(typ, "mpegurl"), strings.Contains(typ, "m3u8"),
		strings.Contains(typ, "hls"), strings.Contains(lowerURL, ".m3u8"):
		return provider.SourceTypeHLS
	case strings.Contains(typ, "mp4"), kit.IsMp4URL(rawURL):
		return provider.SourceTypeMP4
	default:
		return ""
	}
}

// mediaTitle is Animetsu's three-language title object.
type mediaTitle struct {
	English string `json:"english"`
	Romaji  string `json:"romaji"`
	Native  string `json:"native"`
}

// label prefers English, then romaji, then the native title.
func (t mediaTitle) label() string {
	for _, candidate := range []string{t.English, t.Romaji, t.Native} {
		if title := strings.TrimSpace(candidate); title != "" {
			return title
		}
	}
	return ""
}

// coverImage is Animetsu's cover-size set.
type coverImage struct {
	ExtraLarge string `json:"extraLarge"`
	Large      string `json:"large"`
	Medium     string `json:"medium"`
	Small      string `json:"small"`
}

type searchResponse struct {
	Results []searchItem `json:"results"`
}

type searchItem struct {
	AniListID  int        `json:"anilist_id"`
	MALID      int        `json:"mal_id"`
	Title      mediaTitle `json:"title"`
	Format     string     `json:"format"`
	Year       int        `json:"year"`
	SeasonYear int        `json:"seasonYear"`
	Genres     []string   `json:"genres"`
	Overview   string     `json:"description"`
	CoverImage coverImage `json:"cover_image"`
	Poster     string     `json:"poster"`
}

// coverURL returns the largest available catalog artwork.
func (item searchItem) coverURL() string {
	for _, candidate := range []string{
		item.CoverImage.ExtraLarge,
		item.CoverImage.Large,
		item.CoverImage.Medium,
		item.CoverImage.Small,
		item.Poster,
	} {
		if value := strings.TrimSpace(candidate); value != "" {
			return value
		}
	}
	return ""
}

type episodeEntry struct {
	Number int    `json:"ep_num"`
	Name   string `json:"name"`
	Filler bool   `json:"is_filler"`
	Sub    bool   `json:"sub"`
	Dub    bool   `json:"dub"`
}

// audioTracks returns the audio variants the catalog declares, falling back
// to sub so an unflagged episode stays addressable.
func (e episodeEntry) audioTracks() []string {
	var tracks []string
	if e.Sub {
		tracks = append(tracks, provider.AudioSub)
	}
	if e.Dub {
		tracks = append(tracks, provider.AudioDub)
	}
	if len(tracks) == 0 {
		tracks = append(tracks, provider.AudioSub)
	}
	return tracks
}

type serverItem struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Tip     string `json:"tip"`
	Default bool   `json:"default"`
}

type oppaiResponse struct {
	Headers   oppaiHeaders    `json:"headers"`
	Sources   []oppaiSource   `json:"sources"`
	Subtitles []oppaiSubtitle `json:"subtitles"`
	Skips     *skipPair       `json:"skips"`
	Intro     *skipSegment    `json:"intro"`
	Outro     *skipSegment    `json:"outro"`
	Error     string          `json:"error"`
	Server    string          `json:"server"`
}

type oppaiHeaders struct {
	Referer string `json:"Referer"`
}

type oppaiSource struct {
	URL     string `json:"url"`
	Quality string `json:"quality"`
	Type    string `json:"type"`
}

type oppaiSubtitle struct {
	URL     string `json:"url"`
	Label   string `json:"label"`
	Lang    string `json:"lang"`
	Default bool   `json:"default"`
}

type skipPair struct {
	Intro *skipSegment `json:"intro"`
	Outro *skipSegment `json:"outro"`
}

type skipSegment struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	Title string  `json:"title"`
}
