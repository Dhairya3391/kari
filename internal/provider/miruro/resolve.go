package miruro

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"kari/internal/httpclient"
	"kari/internal/lang"
	"kari/internal/provider"
	"kari/internal/provider/anilist"
	"kari/internal/provider/kit"
	"kari/internal/timeouts"
)

// get fetches url with the request context, returning the capped body.
// Non-2xx responses become typed HTTP errors.
func (c *Client) get(ctx context.Context, rawURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("miruro: build request: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("miruro: fetch %s: %w", redactURL(rawURL), err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, &provider.HTTPError{Code: resp.StatusCode, URL: redactURL(rawURL)}
	}
	body, err := httpclient.ReadCapped(resp)
	if err != nil {
		return nil, fmt.Errorf("miruro: read response: %w", err)
	}
	return body, nil
}

// getChunk closes the response as soon as the requested root arrives, so
// unrelated playback backends cannot delay episode navigation. An empty key
// requests only the initial document, which is enough for slug discovery.
func (c *Client) getChunk(ctx context.Context, rawURL, key string) ([]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("miruro: build request: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("miruro: fetch %s: %w", redactURL(rawURL), err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &provider.HTTPError{Code: resp.StatusCode, URL: redactURL(rawURL)}
	}
	limited := &io.LimitedReader{R: resp.Body, N: httpclient.MaxBodyBytes + 1}
	decoder := json.NewDecoder(limited)
	for {
		var body json.RawMessage
		err := decoder.Decode(&body)
		if limited.N <= 0 {
			return nil, httpclient.ErrBodyTooLarge
		}
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("miruro: no %s chunk in response: %w", key, provider.ErrUpstreamChanged)
		}
		if err != nil {
			return nil, fmt.Errorf("miruro: decode streamed document: %w", err)
		}
		if key == "" {
			return body, nil
		}
		var doc svelteDoc
		if err := json.Unmarshal(body, &doc); err != nil {
			return nil, fmt.Errorf("miruro: decode streamed chunk: %w", err)
		}
		if doc.Type == "redirect" {
			return body, nil
		}
		if doc.Type == "chunk" && len(doc.Data) > 0 {
			if root, ok := asMap(doc.Data[0]); ok && hasKey(root, key) {
				return body, nil
			}
		}
	}
}

// queryEscape encodes a search query for the URL query string.
func queryEscape(q string) string {
	return url.QueryEscape(strings.TrimSpace(q))
}

// redactURL strips query strings (signed stream tokens, search terms) for
// errors and logs.
func redactURL(rawURL string) string {
	if i := strings.Index(rawURL, "?"); i >= 0 {
		return rawURL[:i]
	}
	return rawURL
}

// resolveShow maps an AniList ID to Miruro watch coordinates, consulting
// the cache first. knownShowID short-circuits the catalog search when the
// caller already holds the Miruro show ID (own episode handles do);
// otherwise titleHint drives one exact-match search, and an empty hint
// falls back to AniList title candidates (cold cross-provider resolves).
func (c *Client) resolveShow(ctx context.Context, anilistID, titleHint, knownShowID string) (showRef, error) {
	anilistID = strings.TrimSpace(anilistID)
	knownShowID = strings.TrimSpace(knownShowID)
	c.mu.Lock()
	if anilistID != "" {
		if ref, ok := c.byAniList[anilistID]; ok && ref.showID != "" {
			if ref.slug != "" {
				c.mu.Unlock()
				return ref, nil
			}
			if knownShowID == "" {
				knownShowID = ref.showID
			}
		}
	}
	slug := ""
	if knownShowID != "" {
		slug = c.slugFor(knownShowID)
	}
	c.mu.Unlock()

	showID := knownShowID
	if showID == "" {
		if anilistID == "" {
			return showRef{}, fmt.Errorf("miruro resolve: missing series id: %w", provider.ErrNoEpisodes)
		}
		titles := showTitles(titleHint)
		found, err := c.searchShowByTitles(ctx, anilistID, titles)
		if err != nil {
			return showRef{}, err
		}
		showID = found
	}
	if slug == "" {
		var err error
		slug, err = c.watchSlug(ctx, showID)
		if err != nil {
			return showRef{}, err
		}
	}
	ref := showRef{showID: showID, slug: slug}
	c.mu.Lock()
	if anilistID != "" {
		c.byAniList[anilistID] = ref
	}
	c.mu.Unlock()
	return ref, nil
}

// showTitles returns titleHint as the single search candidate, or nil when
// the caller has no title and AniList candidates must be fetched instead.
func showTitles(titleHint string) []string {
	if strings.TrimSpace(titleHint) == "" {
		return nil
	}
	return []string{strings.TrimSpace(titleHint)}
}

// searchShowByTitles runs one Miruro search per title and returns the show
// ID whose AniList mapping equals anilistID. With no titles (cold
// cross-provider resolve), AniList supplies the candidates. Matching is
// exact on the upstream's own external IDs — never fuzzy.
func (c *Client) searchShowByTitles(ctx context.Context, anilistID string, titles []string) (string, error) {
	if len(titles) == 0 {
		var err error
		titles, err = c.anilistTitles(ctx, anilistID)
		if err != nil {
			return "", err
		}
	}
	for _, title := range titles {
		if strings.TrimSpace(title) == "" {
			continue
		}
		body, err := c.get(ctx, c.base+"/search/__data.json?q="+queryEscape(title))
		if err != nil {
			return "", fmt.Errorf("miruro resolve: search: %w", err)
		}
		items, err := searchItems(body)
		if err != nil {
			return "", fmt.Errorf("miruro resolve: search: %w", err)
		}
		for _, it := range items {
			if firstExternalID(it.externalIDs, "anilist") == anilistID {
				c.mu.Lock()
				if it.episodeCounts.raw > 0 {
					c.counts[anilistID] = it.episodeCounts
				}
				c.mu.Unlock()
				return it.showID, nil
			}
		}
	}
	return "", fmt.Errorf("miruro resolve: anilist %s absent from catalog: %w", anilistID, provider.ErrNoEpisodes)
}

// anilistTitles fetches AniList title candidates for a cold resolve that
// carries no search hint (cross-provider episodes on a cold cache).
func (c *Client) anilistTitles(ctx context.Context, anilistID string) ([]string, error) {
	id, err := strconv.Atoi(anilistID)
	if err != nil || id <= 0 {
		return nil, fmt.Errorf("miruro resolve: invalid anilist id %q: %w", anilistID, provider.ErrNoEpisodes)
	}
	media, err := anilist.FetchMediaWithEndpoint(ctx, c.http, id, c.gqlBase)
	if err != nil {
		return nil, fmt.Errorf("miruro resolve: anilist titles: %w", err)
	}
	var titles []string
	seen := make(map[string]bool)
	for _, t := range append([]string{
		media.Title.English,
		media.Title.UserPreferred,
		media.Title.Romaji,
		media.Title.Native,
	}, media.Synonyms...) {
		if t = strings.TrimSpace(t); t != "" && !seen[t] {
			seen[t] = true
			titles = append(titles, t)
		}
	}
	if len(titles) == 0 {
		return nil, fmt.Errorf("miruro resolve: no titles for anilist %s: %w", anilistID, provider.ErrNoEpisodes)
	}
	return titles, nil
}

// watchSlug returns the canonical watch slug for showID. The site redirects
// /watch/{id}/x to the canonical slug with an HTTP 301, so a HEAD request is
// enough to learn it — the same trick ani-cli uses. This avoids downloading
// the first SvelteKit document just to read its redirect chunk.
func (c *Client) watchSlug(ctx context.Context, showID string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead,
		fmt.Sprintf("%s/watch/%s/%s?ep=1", c.base, showID, placeholderSlug), nil)
	if err != nil {
		return "", fmt.Errorf("miruro resolve: slug probe: %w", err)
	}
	resp, err := c.probeHTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("miruro resolve: slug probe: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusMovedPermanently || resp.StatusCode == http.StatusFound {
		if location := resp.Header.Get("Location"); location != "" {
			if parsed, err := url.Parse(location); err == nil {
				parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
				if len(parts) >= 3 && parts[0] == "watch" && parts[2] != "" && parts[2] != placeholderSlug {
					return parts[2], nil
				}
			}
		}
	}
	// Fall back to the SvelteKit redirect chunk for deployments that do not
	// issue an HTTP redirect on the plain watch page.
	body, err := c.getChunk(ctx, c.watchURL(showID, placeholderSlug, 1), "")
	if err != nil {
		return "", fmt.Errorf("miruro resolve: slug probe: %w", err)
	}
	if slug := redirectSlug(body); slug != "" {
		return slug, nil
	}
	return placeholderSlug, nil
}

// watchURL builds a watch __data.json URL for an episode number.
func (c *Client) watchURL(showID, slug string, episode int) string {
	if episode <= 0 {
		episode = 1
	}
	return fmt.Sprintf("%s/watch/%s/%s/__data.json?ep=%d", c.base, showID, slug, episode)
}

// fetchWatch loads a watch payload, following one canonical-slug redirect
// when the cached slug went stale.
func (c *Client) fetchWatch(ctx context.Context, ref showRef, episode int, key string) ([]byte, error) {
	body, err := c.getChunk(ctx, c.watchURL(ref.showID, ref.slug, episode), key)
	if err != nil {
		return nil, err
	}
	if slug := redirectSlug(body); slug != "" && slug != ref.slug {
		c.mu.Lock()
		for id, r := range c.byAniList {
			if r.showID == ref.showID {
				r.slug = slug
				c.byAniList[id] = r
			}
		}
		c.mu.Unlock()
		body, err = c.getChunk(ctx, c.watchURL(ref.showID, slug, episode), key)
		if err != nil {
			return nil, err
		}
	}
	return body, nil
}

// watchEpisodes loads the full episode roster for a show.
func (c *Client) watchEpisodes(ctx context.Context, ref showRef, episode int) ([]episodeEntry, error) {
	body, err := c.fetchWatch(ctx, ref, episode, "episodes")
	if err != nil {
		return nil, fmt.Errorf("miruro episodes: %w", err)
	}
	eps, err := watchEpisodes(body)
	if err != nil {
		return nil, fmt.Errorf("miruro episodes: %w", err)
	}
	return eps, nil
}

// loadEpisodes resolves the show and reads its roster once per title. The
// episode list and canonical-title lookups run concurrently during a cold
// load; without this guard both would download the same watch payload.
func (c *Client) loadEpisodes(ctx context.Context, anilistID, titleHint string) (episodeBundle, error) {
	// The title and availability lookups share this key but carry different
	// deadlines. Detach from either caller so the first one to cancel cannot
	// fail the other's joined request; an independent ceiling still bounds it.
	sharedCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeouts.EpisodesOverall)
	defer cancel()
	value, err, _ := c.episodeSF.Do(anilistID, func() (any, error) {
		ref, err := c.resolveShow(sharedCtx, anilistID, titleHint, "")
		if err != nil {
			return nil, err
		}
		eps, err := c.cachedEpisodes(sharedCtx, ref)
		if err != nil {
			return nil, err
		}
		return episodeBundle{ref: ref, eps: eps}, nil
	})
	if err != nil {
		return episodeBundle{}, err
	}
	return value.(episodeBundle), nil
}

// cachedEpisodes returns the show's roster, reusing the watch payload fetched
// by an earlier episode-list or title request. Rosters are stable for a
// session, while stream URLs are not — only the roster is cached here.
func (c *Client) cachedEpisodes(ctx context.Context, ref showRef) ([]episodeEntry, error) {
	c.mu.Lock()
	cached, ok := c.rosters[ref.showID]
	c.mu.Unlock()
	if ok && time.Since(cached.at) < episodeRosterTTL {
		return cached.entries, nil
	}
	eps, err := c.watchEpisodes(ctx, ref, 1)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.rosters[ref.showID] = cachedRoster{entries: eps, at: time.Now()}
	c.mu.Unlock()
	return eps, nil
}

// watchTracks loads the episode's audio tracks plus provider ranking.
func (c *Client) watchTracks(ctx context.Context, ref showRef, episode int) ([]trackEntry, []string, error) {
	body, err := c.fetchWatch(ctx, ref, episode, "tracks")
	if err != nil {
		return nil, nil, fmt.Errorf("miruro resolve: %w", err)
	}
	tracks, order, err := watchTracks(body)
	if err != nil {
		return nil, nil, fmt.Errorf("miruro resolve: %w", err)
	}
	return tracks, order, nil
}

// rankStreams keeps upstream provider order within hard-sub and soft-sub
// groups, with hard subtitles first. Dub requests retain upstream order.
func rankStreams(tracks []trackEntry, order []string, category string) []provider.MediaSource {
	wanted := map[string]bool{provider.AudioSub: true}
	if category == provider.AudioDub {
		wanted = map[string]bool{provider.AudioDub: true}
	} else {
		wanted["ssub"] = true
	}
	byProvider := make(map[string][]providerEntry, len(tracks))
	for _, t := range tracks {
		name := strings.ToLower(strings.TrimSpace(t.track))
		if !wanted[name] {
			continue
		}
		for _, p := range t.providers {
			if strings.TrimSpace(p.name) == "" {
				continue
			}
			byProvider[p.name] = append(byProvider[p.name], providerEntry{name: p.name, servers: p.servers, subtitles: p.subtitles, track: name, skipTimes: p.skipTimes})
		}
	}
	// Upstream ranking first, then any provider the order list omits.
	var names []string
	seen := make(map[string]bool, len(byProvider))
	for _, n := range order {
		if _, ok := byProvider[n]; ok && !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	for n := range byProvider {
		if !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	out := []provider.MediaSource{}
	for _, n := range names {
		for _, entry := range byProvider[n] {
			out = append(out, serverSources(entry)...)
		}
	}
	if category != provider.AudioDub {
		sort.SliceStable(out, func(i, j int) bool {
			return out[i].SubType == provider.SubTypeHard && out[j].SubType != provider.SubTypeHard
		})
	}
	return out
}

// deadHosts are stream hosts that never serve playable video, verified
// live: megap.shiora.top answers master playlists whose every segment is
// a TikTok CDN ad image (305/305 segments, no video track), so mpv can
// only ever show a slideshow. The aggregator would otherwise keep ranking
// these rows above working backends.
var deadHosts = []string{"shiora.top"}

// deadHost reports whether rawURL is served by a known-dead host.
func deadHost(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, dead := range deadHosts {
		if host == dead || strings.HasSuffix(host, "."+dead) {
			return true
		}
	}
	return false
}

// serverSources maps one provider pool's servers to media sources,
// skipping servers without streams (iframe embeds) and non-video files.
func serverSources(pe providerEntry) []provider.MediaSource {
	subType := ""
	switch pe.track {
	case "ssub":
		subType = provider.SubTypeSoft
	case provider.AudioSub:
		subType = provider.SubTypeHard
	}
	var out []provider.MediaSource
	for _, srv := range pe.servers {
		if strings.TrimSpace(srv.server) == "" && strings.TrimSpace(srv.referer) == "" && len(srv.streams) == 0 {
			continue
		}
		subs := make([]provider.SubtitleOption, 0, len(pe.subtitles))
		for _, s := range pe.subtitles {
			if !subtitleFileAllowed(s) {
				continue
			}
			// Upstream language codes are ad-hoc ("in", "ma", "ge", "fi"
			// for Filipino); the label names the real language, so let a
			// curated label win over the code.
			tag := lang.FromCodeOrLabel(strings.TrimSpace(s.language), strings.TrimSpace(s.label))
			if tag == "" {
				tag = "und"
			}
			subs = append(subs, provider.SubtitleOption{
				URL: s.file, Language: tag, Default: s.def, Referer: strings.TrimSpace(srv.referer),
			})
		}
		for _, st := range srv.streams {
			typ := streamType(st)
			if typ == "" {
				continue
			}
			if deadHost(st.url) {
				continue
			}
			quality := kit.QualityLabel(st.quality, typ)
			if label := declaredResolutionLabel(st.resolution); label != "" {
				quality = label
			}
			suppressOrigin := strings.Contains(strings.ToLower(srv.referer), "megaplay.buzz")
			skipTimes := pe.skipTimes
			if skipTimes != nil {
				labelled := *skipTimes
				labelled.Source = "Miruro"
				skipTimes = &labelled
			}
			out = append(out, provider.MediaSource{
				URL:            st.url,
				Quality:        quality,
				Backend:        srv.server,
				Referer:        strings.TrimSpace(srv.referer),
				Type:           typ,
				Subtitles:      subs,
				SubType:        subType,
				ExtraArgs:      demuxerQuirk(st.url, typ),
				SuppressOrigin: suppressOrigin,
				SkipTimes:      skipTimes,
			})
		}
	}
	return out
}

// subtitleFileAllowed decides whether a sidecar is a real caption resource.
// An upstream-declared format wins over the URL extension, which CDNs often
// hide behind opaque paths or signed query strings.
func subtitleFileAllowed(s subtitleEntry) bool {
	switch strings.ToLower(strings.TrimSpace(s.format)) {
	case "vtt", "webvtt", "srt", "ass", "ssa", "ttml", "dfxp", "sbv", "lrc":
		return true
	case "":
		return kit.IsSubtitleURL(s.file)
	default:
		return false
	}
}

// streamType classifies a stream URL for the player layer: explicit mp4
// (or an mp4-shaped URL) becomes progressive, everything else HLS.
func streamType(st streamEntry) string {
	if strings.EqualFold(strings.TrimSpace(st.format), "mp4") || kit.IsMp4URL(st.url) {
		return provider.SourceTypeMP4
	}
	if strings.EqualFold(strings.TrimSpace(st.format), "hls") || strings.Contains(strings.ToLower(st.url), ".m3u8") {
		return provider.SourceTypeHLS
	}
	return ""
}

// declaredResolutionLabel maps an upstream resolution field onto a canonical
// quality label. It returns "" for absent or unrecognised values so callers
// keep whatever quality the API declared.
func declaredResolutionLabel(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	_, label := kit.NormalizeQuality(raw)
	if label == "unknown" {
		return ""
	}
	return label
}

// demuxerQuirk forces the HLS demuxer for playlists mpv cannot sniff: no
// .m3u8 path suffix and a misleading content type (Vidplay answers
// image/jpeg). Extensioned playlists need nothing.
func demuxerQuirk(rawURL, typ string) []string {
	if typ != provider.SourceTypeHLS {
		return nil
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil
	}
	if strings.HasSuffix(strings.ToLower(u.Path), ".m3u8") {
		return nil
	}
	if p := strings.ToLower(path.Base(u.Path)); strings.Contains(p, ".m3u8") {
		return nil
	}
	return []string{"--demuxer=lavf", "--demuxer-lavf-format=hls"}
}
