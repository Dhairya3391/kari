// Package vidgold implements provider.Provider for VidGold
// (https://vidgold.net), a TMDB-keyed embed player for movies, television
// series, and animated content.
//
// Catalog search and episode listings reuse the shared TMDB-keyed streambase.
// Playback resolves through the player's JSON API (https://g.vidgold.vip)
// instead of scraping the embed page. The player cascades over seven stream
// lanes — Aurum, Sovereign, Bullion, Ingot, Nugget, Doubloon, Gilt — and
// ResolveStream queries every one of them so the UI sees all servers and
// qualities, including 4K when a lane provides it.
//
// Every returned stream is directly playable by mpv; header-gated CDNs are
// covered by the Referer/Origin values attached to each source.
package vidgold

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
)

var (
	_ provider.Provider             = (*Client)(nil)
	_ provider.Presenter            = (*Client)(nil)
	_ provider.StreamingProvider    = (*Client)(nil)
	_ provider.AudioLanguagesSource = (*Client)(nil)
)

// Client implements provider.Provider against VidGold and its resolution API.
type Client struct {
	base       *streambase.Base
	httpClient *http.Client
	apiBase    string
	playerBase string
}

// NewClient constructs the VidGold provider with the shared TMDB search base
// and the production VidGold endpoints.
func NewClient(keyPool *tmdb.KeyPool) (*Client, error) {
	return NewClientWithURLs(keyPool, config.VidGoldAPIBase, config.VidGoldPlayerBase)
}

// NewClientWithURLs constructs the VidGold provider with custom upstream
// endpoints, allowing offline tests to mock the VidGold API and player without
// network access.
func NewClientWithURLs(keyPool *tmdb.KeyPool, apiBase, playerBase string) (*Client, error) {
	base, err := streambase.New(keyPool)
	if err != nil {
		return nil, fmt.Errorf("vidgold streambase: %w", err)
	}
	return &Client{
		base:       base,
		httpClient: httpclient.NewWithUserAgent(config.DesktopUserAgent),
		apiBase:    strings.TrimRight(apiBase, "/"),
		playerBase: strings.TrimRight(playerBase, "/"),
	}, nil
}

// Alias implements provider.Presenter with the display name shown in the UI.
func (c *Client) Alias() string { return "VidGold" }

// Name implements provider.Provider with the canonical provider identifier.
func (c *Client) Name() string { return "vidgold" }

// Modes implements provider.Provider, declaring support for movies, TV series,
// and cartoon/animation modes.
func (c *Client) Modes() []provider.Mode {
	return []provider.Mode{
		{Name: provider.ModeMovies, Priority: 2},
		{Name: provider.ModeTV, Priority: 2},
		{Name: provider.ModeCartoon, Priority: 2},
	}
}

// vidgoldAudioLanguages is the dubbed-audio catalog the player advertises.
// Codes come from the player's own language menu; English is listed because
// every title keeps its original track. Declaring them lets settings offer
// per-language filters, and a disabled code hides the matching dubbed rows.
var vidgoldAudioLanguages = []provider.AudioLanguage{
	{Code: "en", Display: "English"},
	{Code: "hi", Display: "Hindi"},
	{Code: "ta", Display: "Tamil"},
	{Code: "te", Display: "Telugu"},
	{Code: "bn", Display: "Bengali"},
	{Code: "ml", Display: "Malayalam"},
	{Code: "fr", Display: "French"},
	{Code: "es", Display: "Spanish"},
	{Code: "pt", Display: "Portuguese"},
	{Code: "ru", Display: "Russian"},
	{Code: "de", Display: "German"},
	{Code: "it", Display: "Italian"},
	{Code: "ar", Display: "Arabic"},
	{Code: "id", Display: "Indonesian"},
	{Code: "tr", Display: "Turkish"},
	{Code: "uk", Display: "Ukrainian"},
}

// AudioLanguages implements provider.AudioLanguagesSource.
func (c *Client) AudioLanguages() []provider.AudioLanguage {
	return vidgoldAudioLanguages
}

// Search delegates title resolution to the shared TMDB-backed streambase.
func (c *Client) Search(ctx context.Context, query string, mode provider.ContentType) ([]provider.SearchResult, error) {
	return c.base.Search(ctx, query, mode)
}

// FetchEpisodes delegates episode and season lookups to the shared TMDB-backed
// streambase.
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

	sources := all
	if len(sources) == 0 {
		if err != nil {
			return nil, err
		}
		return nil, provider.ErrNoSources
	}
	return sources, nil
}

// ResolveStream implements provider.StreamingProvider, pushing playable sources
// to updates once every VidGold lane has answered.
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
