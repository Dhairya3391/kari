// Package anivault implements provider.Provider for AniVault
// (https://www.anivault.co), a Hoshika-backed anime catalog.
//
// Search, episode metadata, and playback all ride AniVault's own /api JSON
// endpoints. Playback fans out over the site's stream lanes (MegaPlay,
// ZokoAnime, direct MP4 mirrors, ReAnime, AnimeHeaven), unwraps AniVault's
// asset proxy so mpv receives direct CDN stream and subtitle URLs, and keeps
// the upstream Referer each proxy declaration carries.
package anivault

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"kari/internal/config"
	"kari/internal/httpclient"
	"kari/internal/logging"
	"kari/internal/provider"
	"kari/internal/provider/anilist"
	"kari/internal/provider/kit"
)

const (
	// providerID is the stable registry identifier and episode-handle segment.
	providerID = "anivault"
)

var (
	_ provider.Provider            = (*Client)(nil)
	_ provider.EpisodeSource       = (*Client)(nil)
	_ provider.EpisodeTitlesSource = (*Client)(nil)
	_ provider.Presenter           = (*Client)(nil)
	_ provider.FeatureSource       = (*Client)(nil)
	_ provider.MovieEpisodeFlow    = (*Client)(nil)
)

// avLog scopes every line from this package with its identity.
var avLog = logging.With("component", "provider.anivault")

// Client implements provider.Provider for AniVault.
type Client struct {
	http        *http.Client
	baseURL     string
	anilistBase string

	mu             sync.Mutex
	shortByAniList map[string]string
}

// NewClient constructs the AniVault provider against production.
func NewClient() (*Client, error) {
	return NewClientWithBases(config.AniVaultBase, config.AniListAPIBase)
}

// NewClientWithBases constructs the AniVault provider against custom site and
// AniList GraphQL endpoints. Tests point both at one httptest server.
func NewClientWithBases(baseURL, anilistBase string) (*Client, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil, fmt.Errorf("anivault: empty base URL")
	}
	return &Client{
		http:           httpclient.NewWithUserAgent(config.DesktopUserAgent),
		baseURL:        baseURL,
		anilistBase:    strings.TrimRight(strings.TrimSpace(anilistBase), "/"),
		shortByAniList: make(map[string]string),
	}, nil
}

// Name implements provider.Provider, returning the stable identifier.
func (c *Client) Name() string { return providerID }

// Alias implements provider.Presenter, providing the display name.
func (c *Client) Alias() string { return "AniVault" }

// Modes implements provider.Provider, registering AniVault for anime.
func (c *Client) Modes() []provider.Mode {
	return []provider.Mode{{Name: provider.ModeAnime, Priority: 2}}
}

// Features implements provider.FeatureSource. Anime supports subtitle and dub
// audio tracks.
func (c *Client) Features(mode provider.ContentType) provider.Features {
	if mode != provider.ModeAnime {
		return provider.Features{}
	}
	return provider.Features{AudioSelection: true}
}

// RequiresEpisodeListForMovies implements provider.MovieEpisodeFlow. AniVault
// resolves movies through the same episode handle flow as series.
func (c *Client) RequiresEpisodeListForMovies() bool { return true }

// Search queries AniVault's Hoshika suggestion catalog. Result IDs stay
// Hoshika-keyed while AniList IDs are attached when matching entries exist so
// cross-provider resolution and history sync keep working.
func (c *Client) Search(ctx context.Context, query string, mode provider.ContentType) ([]provider.SearchResult, error) {
	if mode != provider.ModeAnime {
		return nil, fmt.Errorf("anivault search: unsupported mode %q", mode)
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("anivault search: empty query")
	}
	avLog.Debug("search start", "query", query)

	target := c.apiURL("/search_suggest.php") + "?q=" + url.QueryEscape(query)
	var suggestions []suggestItem
	var suggestErr error
	var alResults []provider.SearchResult
	var alErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		suggestErr = c.getJSON(ctx, target, &suggestions)
	}()
	go func() {
		defer wg.Done()
		if c.anilistBase == "" {
			return
		}
		alResults, alErr = anilist.SearchWithEndpoint(ctx, c.http, query, c.anilistBase)
	}()
	wg.Wait()
	if suggestErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("anivault search: %w", suggestErr)
	}
	if alErr != nil {
		avLog.Debug("anilist enrichment unavailable", "err", alErr)
	}

	byTitle := make(map[string][]provider.SearchResult, len(alResults))
	for _, al := range alResults {
		key := kit.CanonicalTitle(al.Title)
		if key == "" {
			continue
		}
		byTitle[key] = append(byTitle[key], al)
	}

	results := make([]provider.SearchResult, 0, len(suggestions))
	for _, item := range suggestions {
		shortID := strings.TrimSpace(item.ShortID)
		title := strings.TrimSpace(item.Title)
		if shortID == "" || title == "" {
			continue
		}
		mediaType := mediaTypeFor(item.Type)
		result := provider.SearchResult{
			Title:     title,
			ID:        shortID,
			Type:      mode,
			MediaType: mediaType,
			Year:      yearLabel(item.Year),
			CoverURL:  strings.TrimSpace(item.Image),
		}
		if matches := byTitle[kit.CanonicalTitle(title)]; len(matches) > 0 {
			match := matches[0]
			for _, candidate := range matches {
				if candidate.MediaType == mediaType {
					match = candidate
					break
				}
			}
			result.AniListID = match.AniListID
			result.MALID = match.MALID
			if result.Year == "" {
				result.Year = match.Year
			}
			if match.AniListID > 0 {
				c.cacheShortID(strconv.Itoa(match.AniListID), shortID)
			}
		}
		results = append(results, result)
	}
	if len(results) == 0 {
		return nil, provider.ErrNoResults
	}
	avLog.Debug("search done", "query", query, "results", len(results))
	return results, nil
}

// FetchEpisodes lists a title's episodes, emitting one sub and one dub row per
// episode. Hoshika exposes only the first 50 episode titles; missing numbers
// up to the detail total become generic episode rows like the site does.
func (c *Client) FetchEpisodes(ctx context.Context, series provider.SearchResult) ([]provider.Episode, error) {
	shortID, err := c.shortIDForSeries(ctx, series)
	if err != nil {
		return nil, fmt.Errorf("anivault episodes: %w", err)
	}
	avLog.Debug("fetch episodes start", "shortID", shortID)

	var detail detailResponse
	if err := c.getJSON(ctx, c.apiURL("/hoshika/anime/"+url.PathEscape(shortID)), &detail); err != nil {
		return nil, fmt.Errorf("anivault episodes: %w", err)
	}
	if !detail.OK {
		return nil, fmt.Errorf("anivault episodes: %s: %w", detail.Error, provider.ErrNotFound)
	}

	total := detail.Data.Episodes
	var episodesResp episodesResponse
	episodesErr := c.getJSON(ctx, c.apiURL("/hoshika/anime/"+url.PathEscape(shortID)+"/episodes"), &episodesResp)
	if episodesErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(episodesErr, provider.ErrRateLimited) || errors.Is(episodesErr, provider.ErrBlocked) {
			return nil, fmt.Errorf("anivault episodes: %w", episodesErr)
		}
		if total <= 0 && !strings.EqualFold(strings.TrimSpace(detail.Data.Type), "MOVIE") {
			return nil, fmt.Errorf("anivault episodes: %w", episodesErr)
		}
	}
	var items []episodeItem
	if episodesErr == nil && episodesResp.OK {
		items = episodesResp.Data
	}

	titles := make(map[int]string, len(items))
	fillers := make(map[int]bool, len(items))
	maxNumber := 0
	for _, item := range items {
		if item.Number <= 0 {
			continue
		}
		if title := strings.TrimSpace(item.Title); title != "" {
			titles[item.Number] = title
		}
		if item.Filler {
			fillers[item.Number] = true
		}
		if item.Number > maxNumber {
			maxNumber = item.Number
		}
	}
	if total < maxNumber {
		total = maxNumber
	}
	if total <= 0 && len(items) > 0 {
		total = len(items)
	}
	if total <= 0 && strings.EqualFold(strings.TrimSpace(detail.Data.Type), "MOVIE") {
		total = 1
	}
	if total <= 0 {
		return nil, provider.ErrNoEpisodes
	}

	season := kit.ParseSeason(series.Title)
	if season <= 0 {
		season = 1
	}
	out := make([]provider.Episode, 0, total*2)
	for number := 1; number <= total; number++ {
		title := strings.TrimSpace(titles[number])
		if title == "" {
			title = fmt.Sprintf("Episode %d", number)
		}
		for _, audio := range []string{provider.AudioSub, provider.AudioDub} {
			out = append(out, provider.Episode{
				Title:   title,
				ID:      fmt.Sprintf("watch/%s/%s/%s/%d", providerID, shortID, audio, number),
				Episode: number,
				Season:  season,
				Audio:   audio,
				Filler:  fillers[number],
			})
		}
	}
	avLog.Debug("fetch episodes done", "shortID", shortID, "count", len(out))
	return out, nil
}

// FetchEpisodeTitles implements provider.EpisodeTitlesSource using the same
// Hoshika roster titles FetchEpisodes returns.
func (c *Client) FetchEpisodeTitles(ctx context.Context, series provider.SearchResult) (map[int]string, error) {
	episodes, err := c.FetchEpisodes(ctx, series)
	if err != nil {
		return nil, err
	}
	titles := make(map[int]string, len(episodes))
	for _, episode := range episodes {
		if title := strings.TrimSpace(episode.Title); title != "" {
			titles[episode.Episode] = title
		}
	}
	return titles, nil
}

// shortIDForSeries resolves the Hoshika short ID used by the API. Own series
// carry it directly; foreign series arrive AniList-keyed through
// provider.SearchResult.ResolutionID and map back through cache or title.
func (c *Client) shortIDForSeries(ctx context.Context, series provider.SearchResult) (string, error) {
	id := strings.TrimSpace(series.ID)
	origin := strings.TrimSpace(series.Provider)
	if origin == "" || strings.EqualFold(origin, providerID) {
		if id != "" {
			return id, nil
		}
		if series.AniListID > 0 {
			return c.resolveAniListID(ctx, strconv.Itoa(series.AniListID))
		}
		return "", fmt.Errorf("missing series id")
	}
	if id != "" {
		if short := c.cachedShortID(id); short != "" {
			return short, nil
		}
	}
	if series.AniListID > 0 {
		if short := c.cachedShortID(strconv.Itoa(series.AniListID)); short != "" {
			return short, nil
		}
	}
	if title := strings.TrimSpace(series.Title); title != "" {
		short, err := c.findShortIDByTitle(ctx, title, series.MediaType)
		if err != nil {
			return "", err
		}
		if id != "" {
			c.cacheShortID(id, short)
		}
		if series.AniListID > 0 {
			c.cacheShortID(strconv.Itoa(series.AniListID), short)
		}
		return short, nil
	}
	if series.AniListID > 0 {
		return c.resolveAniListID(ctx, strconv.Itoa(series.AniListID))
	}
	if id != "" {
		return c.resolveAniListID(ctx, id)
	}
	return "", fmt.Errorf("missing series id")
}

// findShortIDByTitle maps an AniList title onto AniVault's Hoshika catalog.
func (c *Client) findShortIDByTitle(ctx context.Context, title, mediaType string) (string, error) {
	target := c.apiURL("/search_suggest.php") + "?q=" + url.QueryEscape(title)
	var suggestions []suggestItem
	if err := c.getJSON(ctx, target, &suggestions); err != nil {
		return "", fmt.Errorf("map title %q: %w", title, err)
	}
	want := kit.CanonicalTitle(title)
	var fallback string
	for _, item := range suggestions {
		shortID := strings.TrimSpace(item.ShortID)
		if shortID == "" || kit.CanonicalTitle(item.Title) != want {
			continue
		}
		if mediaType == "" || mediaTypeFor(item.Type) == mediaType {
			return shortID, nil
		}
		if fallback == "" {
			fallback = shortID
		}
	}
	if fallback != "" {
		return fallback, nil
	}
	return "", fmt.Errorf("no Hoshika match for %q: %w", title, provider.ErrNoMatch)
}

// resolveAniListID maps an AniList ID onto AniVault's Hoshika short ID using
// the search cache first, then AniList metadata plus an AniVault title search.
func (c *Client) resolveAniListID(ctx context.Context, mediaID string) (string, error) {
	mediaID = strings.TrimSpace(mediaID)
	if mediaID == "" {
		return "", fmt.Errorf("missing media id")
	}
	if short := c.cachedShortID(mediaID); short != "" {
		return short, nil
	}
	id, err := strconv.Atoi(mediaID)
	if err != nil || id <= 0 {
		return "", fmt.Errorf("media id %q is not an AniList id", mediaID)
	}
	if c.anilistBase == "" {
		return "", fmt.Errorf("cannot map AniList id %d without an AniList endpoint", id)
	}
	media, err := anilist.FetchMediaWithEndpoint(ctx, c.http, id, c.anilistBase)
	if err != nil {
		return "", fmt.Errorf("lookup AniList id %d: %w", id, err)
	}
	title := anilist.PickTitle(media.Title)
	if title == "" {
		return "", fmt.Errorf("AniList id %d has no title", id)
	}
	mediaType := provider.MediaTypeAnime
	if strings.EqualFold(strings.TrimSpace(media.Format), "MOVIE") {
		mediaType = provider.MediaTypeMovie
	}
	short, err := c.findShortIDByTitle(ctx, title, mediaType)
	if err != nil {
		return "", err
	}
	c.cacheShortID(mediaID, short)
	c.cacheShortID(strconv.Itoa(id), short)
	return short, nil
}

// cachedShortID returns a cached AniList-to-Hoshika mapping.
func (c *Client) cachedShortID(anilistID string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.shortByAniList[strings.TrimSpace(anilistID)]
}

// cacheShortID records an AniList-to-Hoshika mapping.
func (c *Client) cacheShortID(anilistID, shortID string) {
	anilistID = strings.TrimSpace(anilistID)
	shortID = strings.TrimSpace(shortID)
	if anilistID == "" || shortID == "" {
		return
	}
	c.mu.Lock()
	c.shortByAniList[anilistID] = shortID
	c.mu.Unlock()
}

// apiURL builds an AniVault API endpoint URL under the configured base.
func (c *Client) apiURL(path string) string {
	return c.baseURL + "/api" + path
}

// getJSON performs a GET request against AniVault and decodes JSON into out.
func (c *Client) getJSON(ctx context.Context, target string, out any) error {
	body, status, err := c.getBody(ctx, target)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusOK:
	case http.StatusNotFound:
		return provider.ErrNotFound
	case http.StatusForbidden:
		return provider.ErrBlocked
	case http.StatusTooManyRequests:
		return provider.ErrRateLimited
	default:
		return &provider.HTTPError{Code: status, URL: redactURL(target)}
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

// getBody performs a GET request with AniVault's browser headers and returns
// the capped response body plus status code so JSON error payloads survive
// non-200 stream lane responses.
func (c *Client) getBody(ctx context.Context, target string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Referer", config.AniVaultReferer)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("fetch %s: %w", redactURL(target), err)
	}
	defer resp.Body.Close()
	body, err := httpclient.ReadCapped(resp)
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("read response: %w", err)
	}
	return body, resp.StatusCode, nil
}

// redactURL strips query strings so search terms and stream tokens stay out
// of error messages and logs.
func redactURL(rawURL string) string {
	if i := strings.IndexByte(rawURL, '?'); i >= 0 {
		return rawURL[:i]
	}
	return rawURL
}

// mediaTypeFor folds Hoshika's format label into shared media types.
func mediaTypeFor(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), "MOVIE") {
		return provider.MediaTypeMovie
	}
	return provider.MediaTypeAnime
}

// yearLabel converts the suggestion payload's nullable year into a string.
func yearLabel(value any) string {
	switch year := value.(type) {
	case float64:
		if year > 0 {
			return strconv.Itoa(int(year))
		}
	case string:
		return strings.TrimSpace(year)
	}
	return ""
}

type suggestItem struct {
	ShortID string `json:"shortId"`
	Title   string `json:"title"`
	Type    string `json:"type"`
	Year    any    `json:"year"`
	Image   string `json:"image"`
}

type detailResponse struct {
	OK    bool       `json:"ok"`
	Data  detailData `json:"data"`
	Error string     `json:"error"`
}

type detailData struct {
	ShortID  string `json:"shortId"`
	Title    string `json:"title"`
	Type     string `json:"type"`
	Episodes int    `json:"episodes"`
}

type episodesResponse struct {
	OK    bool          `json:"ok"`
	Data  []episodeItem `json:"data"`
	Error string        `json:"error"`
}

type episodeItem struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Filler bool   `json:"filler"`
}
