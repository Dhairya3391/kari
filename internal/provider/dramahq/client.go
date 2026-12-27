package dramahq

import (
	"context"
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

const providerID = "dramahq"

var (
	_ provider.Provider      = (*Client)(nil)
	_ provider.EpisodeSource = (*Client)(nil)
	_ provider.Presenter     = (*Client)(nil)
	_ provider.FeatureSource = (*Client)(nil)
)

// Client implements provider.Provider for DramaHQ.
type Client struct {
	http *http.Client
	base string
}

// NewClient constructs the DramaHQ provider with the production origin.
func NewClient() (*Client, error) {
	return NewClientWithBase(config.DramaHQBase)
}

// NewClientWithBase constructs the provider against an explicit origin.
func NewClientWithBase(base string) (*Client, error) {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return nil, fmt.Errorf("dramahq: base URL is required")
	}
	return &Client{http: httpclient.NewWithUserAgent(config.DesktopUserAgent), base: base}, nil
}

// Name implements provider.Provider.
func (c *Client) Name() string { return providerID }

// Alias implements provider.Presenter.
func (c *Client) Alias() string { return "DramaHQ" }

// Modes implements provider.Provider.
func (c *Client) Modes() []provider.Mode {
	return []provider.Mode{
		{Name: provider.ModeMovies, Priority: 2},
		{Name: provider.ModeTV, Priority: 2},
		{Name: provider.ModeAnime, Priority: 2},
		{Name: provider.ModeCartoon, Priority: 2},
	}
}

// Features implements provider.FeatureSource.
func (c *Client) Features(mode provider.ContentType) provider.Features {
	if mode == provider.ModeAnime {
		return provider.Features{AudioSelection: true}
	}
	return provider.Features{}
}

type searchResponse struct {
	Results []searchItem `json:"results"`
}

type searchItem struct {
	ID           int      `json:"id"`
	AnilistID    int      `json:"anilistId"`
	MediaType    string   `json:"mediaType"`
	Title        string   `json:"title"`
	Slug         string   `json:"slug"`
	WatchURL     string   `json:"watchUrl"`
	Year         string   `json:"year"`
	Poster       string   `json:"poster"`
	PosterSm     string   `json:"posterSm"`
	Overview     string   `json:"overview"`
	Genres       []string `json:"genres"`
	GenreIDs     []int    `json:"genreIds"`
	IsAnime      bool     `json:"isAnime"`
	SubMediaType string   `json:"subMediaType"`
}

// Search implements provider.Provider.
func (c *Client) Search(ctx context.Context, query string, mode provider.ContentType) ([]provider.SearchResult, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("dramahq search: empty query")
	}
	target := fmt.Sprintf("%s/api/v1/catalog/search?q=%s", c.base, url.QueryEscape(query))
	var payload searchResponse
	if err := c.getJSON(ctx, target, &payload, map[string]string{"Accept": "application/json"}); err != nil {
		return nil, fmt.Errorf("dramahq search: %w", err)
	}
	out := make([]provider.SearchResult, 0, len(payload.Results))
	for _, item := range payload.Results {
		r, ok := c.mapSearch(item, mode)
		if !ok {
			continue
		}
		out = append(out, r)
	}
	if len(out) == 0 {
		return nil, provider.ErrNoResults
	}
	logging.Debug("dramahq search done", "query", query, "mode", mode, "results", len(out))
	return out, nil
}

func (c *Client) mapSearch(item searchItem, mode provider.ContentType) (provider.SearchResult, bool) {
	if !matchesMode(item, mode) {
		return provider.SearchResult{}, false
	}
	title := kit.Clean(item.Title)
	if title == "" {
		return provider.SearchResult{}, false
	}
	r := provider.SearchResult{
		Title:    title,
		Type:     mode,
		Year:     strings.TrimSpace(item.Year),
		Overview: strings.TrimSpace(item.Overview),
		Genres:   append([]string(nil), item.Genres...),
		CoverURL: firstNonEmpty(item.Poster, item.PosterSm),
	}
	switch mode {
	case provider.ModeAnime:
		id := item.AnilistID
		if id <= 0 {
			id = item.ID
		}
		if id <= 0 {
			return provider.SearchResult{}, false
		}
		r.ID = strconv.Itoa(id)
		r.AniListID = id
		r.MediaType = provider.MediaTypeAnime
		if strings.EqualFold(item.SubMediaType, "movie") {
			r.MediaType = provider.MediaTypeMovie
		}
	case provider.ModeTV:
		if item.ID <= 0 {
			return provider.SearchResult{}, false
		}
		r.ID = strconv.Itoa(item.ID)
		r.TMDBID = item.ID
		r.MediaType = provider.MediaTypeTV
	case provider.ModeMovies:
		if item.ID <= 0 {
			return provider.SearchResult{}, false
		}
		r.ID = strconv.Itoa(item.ID)
		r.TMDBID = item.ID
		r.MediaType = provider.MediaTypeMovie
	case provider.ModeCartoon:
		if item.ID <= 0 {
			return provider.SearchResult{}, false
		}
		r.ID = strconv.Itoa(item.ID)
		r.TMDBID = item.ID
		r.MediaType = provider.MediaTypeCartoon
		if strings.EqualFold(item.MediaType, "tv") {
			r.MediaType = provider.MediaTypeTV
		}
	default:
		return provider.SearchResult{}, false
	}
	return r, true
}

func matchesMode(item searchItem, mode provider.ContentType) bool {
	mt := strings.ToLower(strings.TrimSpace(item.MediaType))
	switch mode {
	case provider.ModeTV:
		return mt == "tv"
	case provider.ModeMovies:
		return mt == "movie"
	case provider.ModeAnime:
		return mt == "anime" || item.IsAnime
	case provider.ModeCartoon:
		if mt == "anime" || item.IsAnime {
			return false
		}
		for _, g := range item.GenreIDs {
			if g == 16 {
				return true
			}
		}
		return false
	default:
		return false
	}
}

type tvDetailResponse struct {
	TMDBID   string     `json:"tmdbId"`
	Slug     string     `json:"slug"`
	WatchURL string     `json:"watchUrl"`
	Seasons  []tvSeason `json:"seasons"`
}

type tvSeason struct {
	SeasonNumber int `json:"seasonNumber"`
	EpisodeCount int `json:"episodeCount"`
}

type tvSeasonResponse struct {
	Episodes     []tvEpisode `json:"episodes"`
	SeasonNumber int         `json:"seasonNumber"`
	TMDBID       json.Number `json:"tmdbId"`
}

type tvEpisode struct {
	EpisodeNumber int    `json:"episodeNumber"`
	SeasonNumber  int    `json:"seasonNumber"`
	Name          string `json:"name"`
	WatchURL      string `json:"watchUrl"`
	IsLocked      bool   `json:"isLocked"`
}

type animeEpisodesResponse struct {
	Episodes []animeEpisode `json:"episodes"`
}

type animeEpisode struct {
	EpisodeNumber int    `json:"episodeNumber"`
	Name          string `json:"name"`
	SeasonNumber  int    `json:"seasonNumber"`
	HasDub        bool   `json:"hasDub"`
	HasSub        bool   `json:"hasSub"`
	IsFiller      bool   `json:"isFiller"`
	IsLocked      bool   `json:"isLocked"`
}

// FetchEpisodes implements provider.EpisodeSource.
func (c *Client) FetchEpisodes(ctx context.Context, series provider.SearchResult) ([]provider.Episode, error) {
	switch {
	case series.MediaType == provider.MediaTypeMovie || (series.Type == provider.ModeMovies && series.MediaType == ""):
		id := series.TMDBID
		if id <= 0 {
			id, _ = strconv.Atoi(strings.TrimSpace(series.ID))
		}
		if id <= 0 {
			return nil, fmt.Errorf("dramahq episodes: invalid movie id %q: %w", series.ID, provider.ErrNoEpisodes)
		}
		title := kit.Clean(series.Title)
		if title == "" {
			title = "Movie"
		}
		return []provider.Episode{{ID: strconv.Itoa(id), TMDBID: id, Title: title}}, nil
	case series.Type == provider.ModeAnime || series.MediaType == provider.MediaTypeAnime:
		return c.fetchAnimeEpisodes(ctx, series)
	default:
		return c.fetchTVEpisodes(ctx, series)
	}
}

func (c *Client) fetchAnimeEpisodes(ctx context.Context, series provider.SearchResult) ([]provider.Episode, error) {
	anilistID := series.AniListID
	if anilistID <= 0 {
		anilistID, _ = strconv.Atoi(strings.TrimSpace(series.ID))
	}
	if anilistID <= 0 {
		return nil, fmt.Errorf("dramahq episodes: invalid anime id %q: %w", series.ID, provider.ErrNoEpisodes)
	}
	target := fmt.Sprintf("%s/api/v1/anime/episodes/%d", c.base, anilistID)
	var payload animeEpisodesResponse
	if err := c.getJSON(ctx, target, &payload, map[string]string{"Accept": "application/json"}); err != nil {
		return nil, fmt.Errorf("dramahq anime episodes: %w", err)
	}
	out := make([]provider.Episode, 0, len(payload.Episodes)*2)
	for _, ep := range payload.Episodes {
		if ep.EpisodeNumber <= 0 {
			continue
		}
		season := ep.SeasonNumber
		if season <= 0 {
			season = 1
		}
		title := kit.Clean(ep.Name)
		if title == "" {
			title = fmt.Sprintf("Episode %d", ep.EpisodeNumber)
		}
		for _, audio := range animeTracks(ep.HasSub, ep.HasDub) {
			out = append(out, provider.Episode{
				Season:  season,
				Episode: ep.EpisodeNumber,
				Title:   title,
				ID:      fmt.Sprintf("watch/dramahq/anime/%d/%s/%d", anilistID, audio, ep.EpisodeNumber),
				Audio:   audio,
				Filler:  ep.IsFiller,
			})
		}
	}
	if len(out) == 0 {
		return nil, provider.ErrNoEpisodes
	}
	return out, nil
}

func animeTracks(hasSub, hasDub bool) []string {
	var tracks []string
	if hasSub {
		tracks = append(tracks, provider.AudioSub)
	}
	if hasDub {
		tracks = append(tracks, provider.AudioDub)
	}
	if len(tracks) == 0 {
		tracks = append(tracks, provider.AudioSub)
	}
	return tracks
}

func (c *Client) fetchTVEpisodes(ctx context.Context, series provider.SearchResult) ([]provider.Episode, error) {
	tmdbID := series.TMDBID
	if tmdbID <= 0 {
		tmdbID, _ = strconv.Atoi(strings.TrimSpace(series.ID))
	}
	if tmdbID <= 0 {
		return nil, fmt.Errorf("dramahq episodes: invalid tmdb id %q: %w", series.ID, provider.ErrNoEpisodes)
	}
	detailURL := fmt.Sprintf("%s/api/v1/catalog/detail/tv/%d", c.base, tmdbID)
	var detail tvDetailResponse
	if err := c.getJSON(ctx, detailURL, &detail, map[string]string{"Accept": "application/json"}); err != nil {
		return nil, fmt.Errorf("dramahq tv detail: %w", err)
	}
	out := make([]provider.Episode, 0)
	for _, season := range detail.Seasons {
		if season.SeasonNumber <= 0 {
			continue
		}
		seasonURL := fmt.Sprintf("%s/api/v1/catalog/tv/%d/season/%d", c.base, tmdbID, season.SeasonNumber)
		var payload tvSeasonResponse
		if err := c.getJSON(ctx, seasonURL, &payload, map[string]string{"Accept": "application/json"}); err != nil {
			return nil, fmt.Errorf("dramahq tv season %d: %w", season.SeasonNumber, err)
		}
		for _, ep := range payload.Episodes {
			if ep.EpisodeNumber <= 0 {
				continue
			}
			seasonNum := ep.SeasonNumber
			if seasonNum <= 0 {
				seasonNum = season.SeasonNumber
			}
			title := kit.Clean(ep.Name)
			if title == "" {
				title = fmt.Sprintf("Episode %d", ep.EpisodeNumber)
			}
			out = append(out, provider.Episode{
				Season:  seasonNum,
				Episode: ep.EpisodeNumber,
				Title:   title,
				ID:      fmt.Sprintf("watch/dramahq/tv/%d/%d/%d", tmdbID, seasonNum, ep.EpisodeNumber),
				TMDBID:  tmdbID,
			})
		}
	}
	if len(out) == 0 {
		return nil, provider.ErrNoEpisodes
	}
	return out, nil
}

func (c *Client) getJSON(ctx context.Context, target string, out any, headers map[string]string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	safeURL := redactURL(target)
	if resp.StatusCode == http.StatusNotFound {
		return provider.ErrNotFound
	}
	if resp.StatusCode == http.StatusForbidden {
		return provider.ErrBlocked
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return provider.ErrRateLimited
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &provider.HTTPError{Code: resp.StatusCode, URL: safeURL}
	}
	body, err := httpclient.ReadCapped(resp)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode json: %w", err)
	}
	return nil
}

func redactURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return raw
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v != "" {
			return v
		}
	}
	return ""
}
