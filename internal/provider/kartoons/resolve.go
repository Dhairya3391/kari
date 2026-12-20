package kartoons

import (
	"context"
	"fmt"
	"net/url"
	"path"
	"strconv"
	"strings"

	"kari/internal/config"
	"kari/internal/lang"
	"kari/internal/provider"
)

// ResolveSource maps a TMDB id to a Kartoons catalog item, finds the episode
// video id for a series, and returns its HLS streams with subtitles.
func (c *Client) ResolveSource(ctx context.Context, mediaID string, episode provider.Episode) ([]provider.MediaSource, error) {
	tmdbID, isSeries, season, epNum, err := parseCoords(mediaID, episode)
	if err != nil {
		return nil, err
	}
	item, err := c.resolveItem(ctx, tmdbID, isSeries)
	if err != nil {
		return nil, err
	}
	kind := "movie"
	itemID := item.ID
	if isSeries {
		kind = "series"
		meta, err := c.fetchMeta(ctx, kind, item.ID)
		if err != nil {
			return nil, err
		}
		videoID := findVideoID(meta.Videos, season, epNum)
		if videoID == "" {
			return nil, fmt.Errorf("kartoons series %q has no S%dE%d: %w",
				item.Name, season, epNum, provider.ErrNoSources)
		}
		itemID = videoID
	}
	streams, err := c.fetchStreams(ctx, kind, itemID)
	if err != nil {
		return nil, err
	}
	sources := mediaSources(streams)
	if len(sources) == 0 {
		return nil, provider.ErrNoSources
	}
	return sources, nil
}

func parseCoords(mediaID string, episode provider.Episode) (int, bool, int, int, error) {
	tmdbID := episode.TMDBID
	if tmdbID <= 0 {
		var err error
		tmdbID, err = strconv.Atoi(strings.TrimSpace(mediaID))
		if err != nil || tmdbID <= 0 {
			return 0, false, 0, 0, fmt.Errorf("invalid tmdb media id %q: %w", mediaID, provider.ErrNoSources)
		}
	}
	isSeries := episode.Season > 0 || episode.Episode > 0
	return tmdbID, isSeries, episode.Season, episode.Episode, nil
}

// resolveItem finds and caches the Kartoons row matching a TMDB id.
func (c *Client) resolveItem(ctx context.Context, tmdbID int, isSeries bool) (catalogItem, error) {
	key := matchCacheKey(tmdbID, isSeries)
	if item, ok := c.cachedItem(key); ok {
		return item, nil
	}
	info, err := c.fetchTMDBTitle(ctx, tmdbID, isSeries)
	if err != nil {
		return catalogItem{}, fmt.Errorf("kartoons tmdb lookup: %w", err)
	}
	searched := false
	var lastErr error
	for _, query := range info.queries {
		if err := ctx.Err(); err != nil {
			return catalogItem{}, err
		}
		items, err := c.searchCatalog(ctx, isSeries, query)
		if err != nil {
			lastErr = err
			continue
		}
		searched = true
		if item, ok := pickCatalogMatch(info, items); ok {
			c.storeItem(key, item)
			return item, nil
		}
	}
	if lastErr != nil && !searched {
		return catalogItem{}, fmt.Errorf("kartoons catalog search: %w", lastErr)
	}
	return catalogItem{}, fmt.Errorf("kartoons has no item for tmdb id %d: %w", tmdbID, provider.ErrNoSources)
}

func matchCacheKey(tmdbID int, isSeries bool) string {
	return fmt.Sprintf("%t:%d", isSeries, tmdbID)
}

func (c *Client) cachedItem(key string) (catalogItem, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	item, ok := c.matchCache[key]
	return item, ok
}

func (c *Client) storeItem(key string, item catalogItem) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.matchCache == nil {
		c.matchCache = make(map[string]catalogItem)
	}
	c.matchCache[key] = item
}

func (c *Client) fetchMeta(ctx context.Context, kind, id string) (metaItem, error) {
	var payload metaResponse
	if err := c.getJSON(ctx, c.resourceURL("meta", kind, id), &payload); err != nil {
		return metaItem{}, fmt.Errorf("kartoons meta: %w", err)
	}
	return payload.Meta, nil
}

func findVideoID(videos []metaVideo, season, episode int) string {
	for _, video := range videos {
		if video.Season == season && video.Episode == episode && strings.TrimSpace(video.ID) != "" {
			return video.ID
		}
	}
	return ""
}

func (c *Client) fetchStreams(ctx context.Context, kind, id string) ([]streamItem, error) {
	var payload streamResponse
	if err := c.getJSON(ctx, c.resourceURL("stream", kind, id), &payload); err != nil {
		return nil, fmt.Errorf("kartoons streams: %w", err)
	}
	return payload.Streams, nil
}

// mediaSources converts Kartoons streams to playable sources. The proxy
// rejects requests without a browser user agent, so every source carries the
// desktop user agent.
func mediaSources(items []streamItem) []provider.MediaSource {
	seenURLs := make(map[string]bool, len(items))
	sources := make([]provider.MediaSource, 0, len(items))
	for _, item := range items {
		rawURL := strings.TrimSpace(item.URL)
		if !playableURL(rawURL) || seenURLs[rawURL] {
			continue
		}
		seenURLs[rawURL] = true
		source := provider.MediaSource{
			URL:       rawURL,
			Quality:   "Auto",
			Type:      streamType(rawURL),
			UserAgent: config.DesktopUserAgent,
		}
		seenSubs := make(map[string]bool, len(item.Subtitles))
		for _, sub := range item.Subtitles {
			subURL := strings.TrimSpace(sub.URL)
			if !playableURL(subURL) || seenSubs[subURL] {
				continue
			}
			seenSubs[subURL] = true
			source.Subtitles = append(source.Subtitles, provider.SubtitleOption{
				URL:      subURL,
				Language: lang.Normalize(sub.Lang),
				Default:  strings.Contains(strings.ToLower(sub.Label), "default"),
			})
		}
		sources = append(sources, source)
	}
	return sources
}

func playableURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return false
	}
	return parsed.Scheme == "http" || parsed.Scheme == "https"
}

func streamType(raw string) string {
	parsed, err := url.Parse(raw)
	if err == nil {
		switch strings.ToLower(path.Ext(parsed.Path)) {
		case ".mp4":
			return provider.SourceTypeMP4
		}
	}
	return provider.SourceTypeHLS
}
