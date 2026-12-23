// Package flystream implements provider.Provider for FlyStream
// (https://flystream.net), a TMDB-keyed index of movies and television
// series.
//
// Search and episode listings reuse the shared TMDB-keyed streambase.
// Playback resolves the title through the site's JSON /api/streams endpoint,
// which returns direct HLS streams tagged with their quality, site name/title,
// and source bucket.
package flystream

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"kari/internal/config"
	"kari/internal/httpclient"
	"kari/internal/provider"
	"kari/internal/provider/streambase"
	"kari/internal/tmdb"
)

const providerID = "flystream"

var (
	_ provider.Provider      = (*Client)(nil)
	_ provider.EpisodeSource = (*Client)(nil)
	_ provider.Presenter     = (*Client)(nil)
)

// Client implements provider.Provider against FlyStream's catalog and stream
// API.
type Client struct {
	base     *streambase.Base
	http     *http.Client
	noRedir  *http.Client
	siteBase string

	anubisMu       sync.Mutex
	anubisCookie   string
	anubisExpires  time.Time
	sessionCookies string
	sessionExpires time.Time
}

// NewClient constructs the FlyStream provider over the production site and
// shared TMDB search base.
func NewClient(keyPool *tmdb.KeyPool) (*Client, error) {
	hc := httpclient.NewWithUserAgent(config.DesktopUserAgent)
	base, err := streambase.NewWithHTTPClient(keyPool, hc)
	if err != nil {
		return nil, fmt.Errorf("flystream streambase: %w", err)
	}
	return &Client{
		base:     base,
		http:     hc,
		noRedir:  httpclient.NewNoRedirect(),
		siteBase: config.FlyStreamBase,
	}, nil
}

// NewClientWithHTTPClient constructs the FlyStream provider against an
// explicit site origin and HTTP client so offline tests can mock the API
// without live traffic.
func NewClientWithHTTPClient(keyPool *tmdb.KeyPool, siteBase string, hc *http.Client) (*Client, error) {
	siteBase = strings.TrimRight(strings.TrimSpace(siteBase), "/")
	if siteBase == "" {
		siteBase = config.FlyStreamBase
	}
	if hc == nil {
		hc = httpclient.NewWithUserAgent(config.DesktopUserAgent)
	}
	base, err := streambase.NewWithHTTPClient(keyPool, hc)
	if err != nil {
		return nil, fmt.Errorf("flystream streambase: %w", err)
	}
	return &Client{
		base:     base,
		http:     hc,
		noRedir:  hc,
		siteBase: siteBase,
	}, nil
}

// Alias implements provider.Presenter with the display name shown in the UI.
func (c *Client) Alias() string { return "FlyStream" }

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
