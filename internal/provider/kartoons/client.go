// Package kartoons implements provider.Provider for Kartoons
// (https://kartoons.to), a cartoons and animation catalog served by its
// Stremio-compatible API.
//
// Search and episode listings reuse the shared TMDB-backed streambase.
// Kartoons keys its catalog by its own "kartoons:..." item ids, so playback
// maps a TMDB id to a Kartoons item by fetching the TMDB title, searching the
// Kartoons catalog, and matching the TMDB poster and title. Stream URLs are
// proxied HLS playlists that reject non-browser user agents, so every source
// carries the desktop user agent.
package kartoons

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"kari/internal/config"
	"kari/internal/httpclient"
	"kari/internal/provider"
	"kari/internal/provider/streambase"
	"kari/internal/tmdb"
)

const (
	providerID      = "kartoons"
	catalogIDMovies = "kartoons_movies"
	catalogIDShows  = "kartoons_shows"
)

var (
	_ provider.Provider      = (*Client)(nil)
	_ provider.Presenter     = (*Client)(nil)
	_ provider.EpisodeSource = (*Client)(nil)
)

type catalogResponse struct {
	Metas []catalogItem `json:"metas"`
}

type catalogItem struct {
	ID          string   `json:"id"`
	Type        string   `json:"type"`
	Name        string   `json:"name"`
	Poster      string   `json:"poster"`
	Background  string   `json:"background"`
	Description string   `json:"description"`
	ReleaseInfo string   `json:"releaseInfo"`
	Genres      []string `json:"genres"`
}

type metaResponse struct {
	Meta metaItem `json:"meta"`
}

type metaItem struct {
	Videos []metaVideo `json:"videos"`
}

type metaVideo struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Season  int    `json:"season"`
	Episode int    `json:"episode"`
}

type streamResponse struct {
	Streams []streamItem `json:"streams"`
}

type streamItem struct {
	Name      string           `json:"name"`
	Title     string           `json:"title"`
	URL       string           `json:"url"`
	Subtitles []streamSubtitle `json:"subtitles"`
}

type streamSubtitle struct {
	URL   string `json:"url"`
	Lang  string `json:"lang"`
	Label string `json:"label"`
}

// Client implements provider.Provider against the Kartoons Stremio API.
type Client struct {
	base       *streambase.Base
	httpClient *http.Client
	keyPool    *tmdb.KeyPool
	apiBase    string
	token      string
	tmdbBase   string

	mu         sync.Mutex
	matchCache map[string]catalogItem
}

// NewClient constructs the Kartoons provider with the bundled API token.
func NewClient(keyPool *tmdb.KeyPool) (*Client, error) {
	return newClient(keyPool, config.KartoonsAPIBase, config.KartoonsToken)
}

// newClient builds a Client against explicit endpoints so offline tests can
// point it at an httptest server.
func newClient(keyPool *tmdb.KeyPool, apiBase, token string) (*Client, error) {
	apiBase = strings.TrimRight(strings.TrimSpace(apiBase), "/")
	token = strings.TrimSpace(token)
	if apiBase == "" {
		return nil, fmt.Errorf("kartoons: API base URL is required")
	}
	if token == "" {
		return nil, fmt.Errorf("kartoons: access token is required")
	}
	base, err := streambase.New(keyPool)
	if err != nil {
		return nil, fmt.Errorf("kartoons streambase: %w", err)
	}
	return &Client{
		base:       base,
		httpClient: httpclient.New(),
		keyPool:    keyPool,
		apiBase:    apiBase,
		token:      token,
		tmdbBase:   config.TMDBAPIBase,
	}, nil
}

// Alias implements provider.Presenter with the display name shown in the UI.
func (c *Client) Alias() string { return "Kartoons" }

// Name implements provider.Provider with the canonical provider identifier.
func (c *Client) Name() string { return providerID }

// Modes implements provider.Provider, declaring support for movies, TV series,
// and cartoon/animation modes.
func (c *Client) Modes() []provider.Mode {
	return []provider.Mode{
		{Name: provider.ModeMovies, Priority: 2},
		{Name: provider.ModeTV, Priority: 2},
		{Name: provider.ModeCartoon, Priority: 2},
	}
}

// Search delegates title discovery to the shared TMDB-backed streambase.
func (c *Client) Search(ctx context.Context, query string, mode provider.ContentType) ([]provider.SearchResult, error) {
	return c.base.Search(ctx, query, mode)
}

// FetchEpisodes delegates season and episode listings to the shared
// TMDB-backed streambase.
func (c *Client) FetchEpisodes(ctx context.Context, series provider.SearchResult) ([]provider.Episode, error) {
	return c.base.FetchEpisodes(ctx, series)
}

// searchCatalog searches one Kartoons catalog for query.
func (c *Client) searchCatalog(ctx context.Context, isSeries bool, query string) ([]catalogItem, error) {
	kind, catalogID := "movie", catalogIDMovies
	if isSeries {
		kind, catalogID = "series", catalogIDShows
	}
	endpoint := c.apiBase + "/catalog/" + url.PathEscape(kind) + "/" + catalogID
	if query = strings.TrimSpace(query); query != "" {
		endpoint += "/search=" + escapeStremioValue(query)
	}
	endpoint += ".json?token=" + url.QueryEscape(c.token)
	var payload catalogResponse
	if err := c.getJSON(ctx, endpoint, &payload); err != nil {
		return nil, err
	}
	return payload.Metas, nil
}

// resourceURL builds one Kartoons meta or stream resource URL.
func (c *Client) resourceURL(resource, kind, id string) string {
	return c.apiBase + "/" + url.PathEscape(resource) + "/" +
		url.PathEscape(kind) + "/" + url.PathEscape(id) + ".json?token=" +
		url.QueryEscape(c.token)
}

// escapeStremioValue percent-encodes a value inside a Stremio extras path
// segment, where "&" and "=" would break the key=value framing.
func escapeStremioValue(value string) string {
	return strings.NewReplacer("&", "%26", "=", "%3D").Replace(url.PathEscape(value))
}

func (c *Client) getJSON(ctx context.Context, endpoint string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("create kartoons request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", config.DesktopUserAgent)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("kartoons request: %w", ctxErr)
		}
		return fmt.Errorf("kartoons request: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return &provider.HTTPError{Code: resp.StatusCode, URL: redactQuery(endpoint)}
	}
	body, err := httpclient.ReadCapped(resp)
	if err != nil {
		return fmt.Errorf("read kartoons response: %w", err)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode kartoons response: %w", err)
	}
	return nil
}

// redactQuery strips the access token from an endpoint before it appears in
// an error value or log line.
func redactQuery(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return endpoint
	}
	parsed.RawQuery = ""
	return parsed.String()
}
