// Package kissbae implements provider.Provider for KissBae
// (https://kissbae.com), a TMDB-keyed index of Asian dramas, movies, and
// reality shows.
//
// Search and episode listings use the shared TMDB catalog. Playback resolves
// the title's KissBae slug through the site's JSON search API, reads the
// streaming servers listed in the watch page's server-rendered payload, and
// resolves the supported embeds directly: Vidozen embeds carry their signed
// HLS master and subtitle tracks in page state, while VidBolt exposes a
// token-gated /api/resolve call. KissBae only indexes the first season of each
// series, so later seasons report no sources instead of playing the wrong
// episode.
package kissbae

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"kari/internal/config"
	"kari/internal/httpclient"
	"kari/internal/provider"
	"kari/internal/provider/streambase"
	"kari/internal/tmdb"
	"kari/internal/util"
)

const providerID = "kissbae"

var (
	_ provider.Provider      = (*Client)(nil)
	_ provider.EpisodeSource = (*Client)(nil)
	_ provider.Presenter     = (*Client)(nil)
)

// Client implements provider.Provider against KissBae's catalog and embed
// servers over the shared TMDB search base.
type Client struct {
	base      *streambase.Base
	http      *http.Client
	siteBase  string
	slugCache *util.BoundedCache[string]
}

// NewClient constructs the KissBae provider over the production origins.
func NewClient(keyPool *tmdb.KeyPool) (*Client, error) {
	return NewClientWithHTTPClient(keyPool, config.KissBaeBase, nil)
}

// NewClientWithHTTPClient constructs the provider against an explicit site
// origin and HTTP client so offline tests can route every upstream host to a
// local test server.
func NewClientWithHTTPClient(keyPool *tmdb.KeyPool, siteBase string, hc *http.Client) (*Client, error) {
	base, err := streambase.NewWithHTTPClient(keyPool, hc)
	if err != nil {
		return nil, fmt.Errorf("kissbae streambase: %w", err)
	}
	siteBase = strings.TrimRight(strings.TrimSpace(siteBase), "/")
	if siteBase == "" {
		siteBase = config.KissBaeBase
	}
	if hc == nil {
		hc = httpclient.New()
	}
	return &Client{
		base:      base,
		http:      hc,
		siteBase:  siteBase,
		slugCache: util.NewBoundedCache[string](slugCacheSize),
	}, nil
}

// Alias implements provider.Presenter with the display name shown in the UI.
func (c *Client) Alias() string { return "KissBae" }

// Name implements provider.Provider with the canonical provider identifier.
func (c *Client) Name() string { return providerID }

// Modes implements provider.Provider, declaring movie and television support.
func (c *Client) Modes() []provider.Mode {
	return []provider.Mode{
		{Name: provider.ModeMovies, Priority: 2},
		{Name: provider.ModeTV, Priority: 2},
	}
}

// Search delegates title discovery to the shared TMDB catalog index.
func (c *Client) Search(ctx context.Context, query string, mode provider.ContentType) ([]provider.SearchResult, error) {
	return c.base.Search(ctx, query, mode)
}

// FetchEpisodes lists episodes from TMDB, dropping seasons past the first
// because KissBae's catalog only carries season 1. Hiding them keeps the
// roster aligned with what this provider can actually resolve.
func (c *Client) FetchEpisodes(ctx context.Context, series provider.SearchResult) ([]provider.Episode, error) {
	episodes, err := c.base.FetchEpisodes(ctx, series)
	if err != nil {
		return nil, err
	}
	kept := episodes[:0]
	for _, episode := range episodes {
		if episode.Season <= 1 {
			kept = append(kept, episode)
		}
	}
	if len(kept) == 0 {
		return nil, provider.ErrNoEpisodes
	}
	return kept, nil
}
