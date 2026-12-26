// Package videasy implements provider.Provider for Videasy
// (https://player.videasy.org), a TMDB-keyed embed player for movies and
// television series.
//
// Catalog search and episode listings reuse the shared TMDB-keyed
// streambase. Playback resolves through the player's sources API
// (https://api.videasy.org) instead of loading the embed page: every
// request carries an x-cap-pass header minted by solving the site's cap.js
// proof-of-work (hashwx WASM plus a browser-instrumentation result), after
// which each advertised lane returns a directly playable HLS/MP4 stream.
//
// The player's self-hosted library lane is intentionally not used: its
// segments are encrypted for the in-browser segment decoder and cannot be
// handed to mpv as a direct URL.
package videasy

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"kari/internal/capjs"
	"kari/internal/config"
	"kari/internal/httpclient"
	"kari/internal/provider"
	"kari/internal/provider/streambase"
	"kari/internal/timeouts"
	"kari/internal/tmdb"
)

var (
	_ provider.Provider      = (*Client)(nil)
	_ provider.EpisodeSource = (*Client)(nil)
	_ provider.Presenter     = (*Client)(nil)
)

// providerID is the stable registry identifier.
const providerID = "videasy"

// Client implements provider.Provider against Videasy's sources API.
type Client struct {
	base       *streambase.Base
	httpClient *http.Client
	apiBase    string
	playerBase string
	cap        *capjs.Solver
}

// NewClient constructs the Videasy provider with the shared TMDB search base
// and the production Videasy endpoints.
func NewClient(keyPool *tmdb.KeyPool) (*Client, error) {
	return NewClientWithURLs(keyPool, config.VideasyAPIBase, config.VideasyPlayerBase, config.VideasyCapKey)
}

// NewClientWithURLs constructs the Videasy provider with custom upstream
// endpoints, allowing offline tests to mock the sources and cap servers.
func NewClientWithURLs(keyPool *tmdb.KeyPool, apiBase, playerBase, capKey string) (*Client, error) {
	apiBase = strings.TrimRight(strings.TrimSpace(apiBase), "/")
	playerBase = strings.TrimRight(strings.TrimSpace(playerBase), "/")
	capKey = strings.TrimSpace(capKey)
	if apiBase == "" || playerBase == "" || capKey == "" {
		return nil, fmt.Errorf("videasy: API base, player base, and cap key are required")
	}
	base, err := streambase.New(keyPool)
	if err != nil {
		return nil, fmt.Errorf("videasy streambase: %w", err)
	}
	httpClient := httpclient.NewWithUserAgent(config.DesktopUserAgent)
	capSolver, err := capjs.New(httpClient, apiBase, capKey, playerBase, playerBase+"/", config.VideasyHashwxWASM, timeouts.VideasyCap)
	if err != nil {
		return nil, fmt.Errorf("videasy cap solver: %w", err)
	}
	return &Client{
		base:       base,
		httpClient: httpClient,
		apiBase:    apiBase,
		playerBase: playerBase,
		cap:        capSolver,
	}, nil
}

// Alias implements provider.Presenter with the user-facing display name.
func (c *Client) Alias() string { return "Videasy" }

// Name implements provider.Provider with the canonical provider identifier.
func (c *Client) Name() string { return providerID }

// Modes implements provider.Provider, declaring support for movies, TV
// series, and cartoon/animation modes.
func (c *Client) Modes() []provider.Mode {
	return []provider.Mode{
		{Name: provider.ModeMovies, Priority: 2},
		{Name: provider.ModeTV, Priority: 2},
		{Name: provider.ModeCartoon, Priority: 2},
	}
}

// Search delegates title resolution to the shared TMDB-backed streambase.
func (c *Client) Search(ctx context.Context, query string, mode provider.ContentType) ([]provider.SearchResult, error) {
	return c.base.Search(ctx, query, mode)
}

// FetchEpisodes delegates episode and season lookups to the shared
// TMDB-backed streambase.
func (c *Client) FetchEpisodes(ctx context.Context, series provider.SearchResult) ([]provider.Episode, error) {
	return c.base.FetchEpisodes(ctx, series)
}

// ResolveSource resolves playable media sources for one episode through the
// sources API lanes.
func (c *Client) ResolveSource(ctx context.Context, mediaID string, episode provider.Episode) ([]provider.MediaSource, error) {
	tmdbID, mediaType, season, epNum, err := parseCoordinates(mediaID, episode)
	if err != nil {
		return nil, err
	}
	return c.resolveSources(ctx, tmdbID, mediaType, season, epNum)
}

func parseCoordinates(mediaID string, episode provider.Episode) (int, string, int, int, error) {
	tmdbID := episode.TMDBID
	if tmdbID <= 0 {
		var err error
		tmdbID, err = strconv.Atoi(strings.TrimSpace(mediaID))
		if err != nil || tmdbID <= 0 {
			return 0, "", 0, 0, fmt.Errorf("videasy resolve: invalid TMDB id %q: %w", mediaID, provider.ErrNoSources)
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
