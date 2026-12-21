// Package cinecat implements provider.Provider for Cinecat (https://beta.cinecat.eu),
// a streaming web application for movies, television series, and animated content.
//
// Catalog search and episode listings reuse the shared TMDB-keyed streambase.
// Playback streams resolve from Cinecat's adaptive ZCDN edge, its self-hosted
// Aphrodite content edge, plus every lane the upstream sources API currently
// advertises, enriched with multi-language subtitles from the Granite subtitle
// service.
//
// Every returned HLS playlist is directly playable by mpv without local helper proxies.
package cinecat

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
	"kari/internal/provider/aphrodite"
	"kari/internal/provider/streambase"
	"kari/internal/tmdb"
)

var (
	_ provider.Provider          = (*Client)(nil)
	_ provider.Presenter         = (*Client)(nil)
	_ provider.StreamingProvider = (*Client)(nil)
)

const (
	// capCooldown holds the proof-of-work gate closed; cap.js answers stay
	// blocked for a long time.
	capCooldown = 30 * time.Minute
	// rateLimitCooldown is short: a single 429 from burst fan-out must not
	// hide both gated lanes for half an hour.
	rateLimitCooldown = 2 * time.Minute
)

// Client implements provider.Provider against the Cinecat catalog and CDN.
type Client struct {
	base       *streambase.Base
	httpClient *http.Client
	// gatedClient skips retries so a 429 reaches the status check that closes
	// the cap gate instead of becoming a retry-give-up transport error.
	gatedClient   *http.Client
	cdnBase       string
	aphroditeBase string
	subsBase      string
	siteBase      string
	sourcesBase   string
	// contentGate mints and signs the Aphrodite content edge's PoW session.
	contentGate *aphrodite.Gate

	// capGate caches the upstream cap.js block and Cloudflare rate limit. The
	// ZCDN and sources lanes answer 401 until a browser solves their challenge
	// and 429 while throttled; retrying them for every title only adds latency,
	// so both lanes are skipped for a while after either response. Aphrodite
	// uses its own PoW session gate and subtitles remain ungated.
	capMu         sync.Mutex
	capBlockedTil time.Time
}

// capGateOpen reports whether the gated lanes are worth trying.
func (c *Client) capGateOpen() bool {
	c.capMu.Lock()
	defer c.capMu.Unlock()
	return time.Now().After(c.capBlockedTil)
}

// markCapRequired skips the gated lanes until cooldown elapses.
func (c *Client) markCapRequired(cooldown time.Duration) {
	c.capMu.Lock()
	c.capBlockedTil = time.Now().Add(cooldown)
	c.capMu.Unlock()
}

// NewClient constructs the Cinecat provider using the shared TMDB search base
// and production CDN endpoints.
func NewClient(keyPool *tmdb.KeyPool) (*Client, error) {
	return NewClientWithURLs(
		keyPool,
		config.CinecatCDNBase,
		config.CinecatAphroditeBase,
		config.CinecatSubsBase,
		config.CinecatBase,
		config.CinecatSourcesAPIBase,
	)
}

// NewClientWithURLs constructs the Cinecat provider with custom upstream endpoints,
// allowing offline tests to mock CDN, Aphrodite, subtitle, and sources servers
// without network access.
func NewClientWithURLs(keyPool *tmdb.KeyPool, cdnBase, aphroditeBase, subsBase, siteBase, sourcesBase string) (*Client, error) {
	base, err := streambase.New(keyPool)
	if err != nil {
		return nil, fmt.Errorf("cinecat streambase: %w", err)
	}
	httpClient := httpclient.NewWithUserAgent(config.DesktopUserAgent)
	client := &Client{
		base:          base,
		httpClient:    httpClient,
		gatedClient:   httpclient.NewNoRedirect(),
		cdnBase:       strings.TrimRight(cdnBase, "/"),
		aphroditeBase: strings.TrimRight(aphroditeBase, "/"),
		subsBase:      strings.TrimRight(subsBase, "/"),
		siteBase:      strings.TrimRight(siteBase, "/"),
		sourcesBase:   strings.TrimRight(sourcesBase, "/"),
	}
	client.contentGate, err = aphrodite.NewGate(httpClient, client.aphroditeBase, client.siteBase+"/")
	if err != nil {
		return nil, fmt.Errorf("cinecat aphrodite gate: %w", err)
	}
	return client, nil
}

// Alias implements provider.Presenter with the display name shown in the UI.
func (c *Client) Alias() string { return "Cinecat" }

// Name implements provider.Provider with the canonical provider identifier.
func (c *Client) Name() string { return "cinecat" }

// Modes implements provider.Provider, declaring support for movies, TV series,
// and cartoon/animation modes.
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

// FetchEpisodes delegates episode and season lookups to the shared TMDB-backed streambase.
func (c *Client) FetchEpisodes(ctx context.Context, series provider.SearchResult) ([]provider.Episode, error) {
	return c.base.FetchEpisodes(ctx, series)
}

// ResolveSource resolves playable media sources synchronously by collecting
// incremental arrivals from ResolveStream.
func (c *Client) ResolveSource(ctx context.Context, mediaID string, episode provider.Episode) ([]provider.MediaSource, error) {
	tmdbID, mediaType, season, epNum, err := parseCoordinates(mediaID, episode)
	if err != nil {
		return nil, err
	}

	ch := make(chan []provider.MediaSource, 8)
	var all []provider.MediaSource
	done := make(chan struct{})

	go func() {
		defer close(done)
		for batch := range ch {
			all = append(all, batch...)
		}
	}()

	err = c.fetchSources(ctx, tmdbID, mediaType, season, epNum, ch)
	close(ch)
	<-done

	if err != nil && len(all) == 0 {
		return nil, err
	}
	if len(all) == 0 {
		return nil, provider.ErrNoSources
	}
	return provider.FilterDirectSources(all), nil
}

// ResolveStream implements provider.StreamingProvider, pushing playable sources
// to updates as soon as streams and subtitles are prepared.
func (c *Client) ResolveStream(
	ctx context.Context,
	mediaID string,
	episode provider.Episode,
	updates chan<- []provider.MediaSource,
) error {
	tmdbID, mediaType, season, epNum, err := parseCoordinates(mediaID, episode)
	if err != nil {
		return err
	}
	return c.fetchSources(ctx, tmdbID, mediaType, season, epNum, updates)
}
