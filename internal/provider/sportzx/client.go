// Package sportzx implements provider.Provider for the SportzX live sports
// API (com.sportzx.live). The upstream serves encrypted JSON payloads: each
// endpoint answers {"data":"<token>"} whose scheme is chosen by the first
// decoded byte (V4 AES-128-GCM + HMAC, V3 custom sponge PRF, or legacy
// AES-CBC). Keys derive only from the APK signing certificate digest, so the
// codec decodes offline. Kari reads the event schedule and sports channel
// catalog, then resolves each channel's direct HLS/MP4 lanes. DRM-protected
// DASH lanes and embed pages are skipped because mpv cannot play them.
package sportzx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"kari/internal/config"
	"kari/internal/httpclient"
	"kari/internal/logging"
	"kari/internal/provider"
	"kari/internal/provider/kit"
)

var (
	_ provider.Provider           = (*Client)(nil)
	_ provider.EpisodeSource      = (*Client)(nil)
	_ provider.FeatureSource      = (*Client)(nil)
	_ provider.Presenter          = (*Client)(nil)
	_ provider.LiveStreamVerifier = (*Client)(nil)
)

// sportzxLog scopes every line from this package with its identity.
var sportzxLog = logging.With("provider", "sportzx")

const (
	// handlePrefix marks SportzX handles in search results and history.
	handlePrefix = "sportzx:"
	// kindEvent marks a scheduled event handle; kindChannel marks an always-on
	// sports channel handle. Both resolve through channels/<id>.json.
	kindEvent   = "event"
	kindChannel = "channel"
	// catalogTTL keeps the live snapshot fresh without refetching on every
	// keystroke. Live events change slowly during a browsing session.
	catalogTTL = 90 * time.Second
	// catalogFetchTimeout is independent of the caller's search budget: the
	// fetch is shared by every concurrent search.
	catalogFetchTimeout = 20 * time.Second
	// catalogCacheKey is the singleflight key for the catalog refresh.
	catalogCacheKey = "catalog"
	// eventTimeLayout is the event kickoff/end format SportzX publishes, e.g.
	// "2026/12/12 22:00:00 +0000".
	eventTimeLayout = "2006/01/02 15:04:05 -0700"
)

// scalarString decodes a JSON field that may be a string or a number (event
// ids are numbers, category ids are strings).
type scalarString string

// UnmarshalJSON accepts a JSON string or number and stores its text form.
func (s *scalarString) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "null" || trimmed == "" {
		*s = ""
		return nil
	}
	if trimmed[0] == '"' {
		var v string
		if err := json.Unmarshal(data, &v); err != nil {
			return err
		}
		*s = scalarString(v)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(data, &n); err != nil {
		return err
	}
	*s = scalarString(n.String())
	return nil
}

// envelope is the encrypted response wrapper every SportzX endpoint returns.
type envelope struct {
	Data string `json:"data"`
}

// eventInfo carries the schedule and artwork fields of an event.
type eventInfo struct {
	TeamA       string `json:"teamA"`
	TeamB       string `json:"teamB"`
	TeamAFlag   string `json:"teamAFlag"`
	TeamBFlag   string `json:"teamBFlag"`
	EventName   string `json:"eventName"`
	EventBanner string `json:"eventBanner"`
	StartTime   string `json:"startTime"`
	EndTime     string `json:"endTime"`
}

// event is one scheduled match from events.json.
type event struct {
	ID        scalarString `json:"id"`
	Title     string       `json:"title"`
	Image     string       `json:"image"`
	Cat       string       `json:"cat"`
	EventInfo eventInfo    `json:"eventInfo"`
	Publish   scalarString `json:"publish"`
}

// sportsCategory is one always-on sports channel group from cats/sports.json.
type sportsCategory struct {
	ID    scalarString `json:"id"`
	Title string       `json:"title"`
	Image string       `json:"image"`
	Cat   string       `json:"cat"`
}

// channelLane is one stream entry from channels/<id>.json.
type channelLane struct {
	Title string       `json:"title"`
	Link  string       `json:"link"`
	API   string       `json:"api"`
	Type  scalarString `json:"type"`
}

// liveEntry is one search result plus the lowercase text used to match it
// and its guide order (airing events first, then upcoming, channels last).
type liveEntry struct {
	result   provider.SearchResult
	haystack string
	order    int
}

// Client implements provider.Provider against the SportzX live API.
type Client struct {
	httpClient *http.Client
	baseURL    string
	sf         singleflight.Group
	mu         sync.Mutex
	entries    []liveEntry
	fetchedAt  time.Time
}

// NewClient constructs the SportzX provider against the public API host.
func NewClient() (*Client, error) {
	return NewClientWithBase(config.SportzXBaseURL, httpclient.NewWithUserAgent(config.AndroidUAConst))
}

// NewClientWithBase constructs the SportzX provider against an explicit host
// and HTTP client for testing and mock environments.
func NewClientWithBase(base string, hc *http.Client) (*Client, error) {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return nil, fmt.Errorf("sportzx: base URL is required")
	}
	if hc == nil {
		return nil, fmt.Errorf("sportzx: HTTP client is required")
	}
	return &Client{httpClient: hc, baseURL: base}, nil
}

// Name implements provider.Provider.
func (c *Client) Name() string { return "sportzx" }

// Alias implements provider.Presenter.
func (c *Client) Alias() string { return "SportzX" }

// Modes implements provider.Provider. SportzX serves live sports events and
// always-on sports channels.
func (c *Client) Modes() []provider.Mode {
	return []provider.Mode{{Name: provider.ModeLive, Priority: 3}}
}

// Features implements provider.FeatureSource. Live events change during the
// day, so the live list is browsable without a query and never cached.
func (c *Client) Features(mode provider.ContentType) provider.Features {
	if mode != provider.ModeLive {
		return provider.Features{}
	}
	return provider.Features{
		AllowEmptyQuery:   true,
		NoCachedSearches:  true,
		SearchPlaceholder: "Search live sports events or channels…",
	}
}

// Search lists live events and sports channels matching query by title,
// league, or team. An empty query returns the whole catalog.
func (c *Client) Search(ctx context.Context, query string, mode provider.ContentType) ([]provider.SearchResult, error) {
	if mode != provider.ModeLive {
		return nil, provider.ErrNoResults
	}
	entries, err := c.catalog(ctx)
	if err != nil {
		return nil, fmt.Errorf("sportzx search: %w", err)
	}
	needle := strings.ToLower(strings.TrimSpace(query))
	results := make([]provider.SearchResult, 0, len(entries))
	for _, entry := range entries {
		if needle != "" && !strings.Contains(entry.haystack, needle) {
			continue
		}
		results = append(results, entry.result)
	}
	if len(results) == 0 {
		return nil, provider.ErrNoResults
	}
	return results, nil
}

// FetchEpisodes returns the single playable unit a live row has. The live
// flow resolves straight from the search result, but history resumes and the
// generic pipeline still expect an episode listing.
func (c *Client) FetchEpisodes(_ context.Context, series provider.SearchResult) ([]provider.Episode, error) {
	if strings.TrimSpace(series.ID) == "" {
		return nil, provider.ErrNoEpisodes
	}
	return []provider.Episode{{Title: series.Title, ID: series.ID}}, nil
}

// ResolveSource reads channels/<id>.json and maps every directly playable
// lane. DRM DASH manifests and embed pages are skipped because mpv cannot
// open them; failing to find any playable lane reports ErrNoSources.
func (c *Client) ResolveSource(ctx context.Context, mediaID string, episode provider.Episode) ([]provider.MediaSource, error) {
	_, id, ok := parseHandle(mediaID)
	if !ok {
		_, id, ok = parseHandle(episode.ID)
	}
	if !ok {
		return nil, fmt.Errorf("sportzx resolve: invalid handle %q: %w", mediaID, provider.ErrNoSources)
	}

	lanes, err := c.fetchLanes(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("sportzx resolve: %w", err)
	}
	sources := make([]provider.MediaSource, 0, len(lanes))
	for _, lane := range lanes {
		source, ok := laneSource(lane)
		if !ok {
			continue
		}
		sources = append(sources, source)
	}
	sources = kit.DedupeSources(sources)
	sources = provider.FilterDirectSources(sources)
	if len(sources) == 0 {
		return nil, fmt.Errorf("sportzx channel %q has no directly playable lanes: %w", id, provider.ErrNoSources)
	}
	sportzxLog.Debug("sportzx resolve done", "handle", mediaID, "lanes", len(lanes), "sources", len(sources))
	return sources, nil
}

// VerifyLiveStream implements provider.LiveStreamVerifier.
func (c *Client) VerifyLiveStream(ctx context.Context, mode provider.ContentType, source provider.MediaSource) error {
	if mode != provider.ModeLive {
		return nil
	}
	return provider.VerifyLiveStream(ctx, c.httpClient, source)
}

// catalog returns the cached live snapshot, refreshing it when stale. A
// failed refresh keeps serving the previous snapshot so a transient upstream
// outage does not empty the live tab.
func (c *Client) catalog(ctx context.Context) ([]liveEntry, error) {
	if cached, ok := c.freshEntries(); ok {
		return cached, nil
	}

	result := c.sf.DoChan(catalogCacheKey, func() (any, error) {
		if cached, ok := c.freshEntries(); ok {
			return cached, nil
		}
		fetchCtx, cancel := context.WithTimeout(context.Background(), catalogFetchTimeout)
		defer cancel()
		entries, err := c.fetchCatalog(fetchCtx)
		if err != nil {
			if stale := c.cachedEntries(); len(stale) > 0 {
				sportzxLog.Debug("catalog refresh failed; serving cached entries", "err", err)
				return stale, nil
			}
			return nil, err
		}
		c.mu.Lock()
		c.entries = entries
		c.fetchedAt = time.Now()
		c.mu.Unlock()
		return entries, nil
	})

	select {
	case res := <-result:
		if res.Err != nil {
			return nil, res.Err
		}
		entries, ok := res.Val.([]liveEntry)
		if !ok {
			return nil, fmt.Errorf("sportzx catalog: unexpected result type")
		}
		return entries, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// freshEntries returns the cached snapshot while it is within its TTL.
func (c *Client) freshEntries() ([]liveEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) == 0 || time.Since(c.fetchedAt) >= catalogTTL {
		return nil, false
	}
	return c.entries, true
}

// cachedEntries returns the cached snapshot regardless of age.
func (c *Client) cachedEntries() []liveEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.entries
}

// fetchCatalog reads the event schedule and sports channel catalog and maps
// every entry to a live search result. Either endpoint alone is enough to
// keep the live tab populated; both failing is an error.
func (c *Client) fetchCatalog(ctx context.Context) ([]liveEntry, error) {
	entries := make([]liveEntry, 0, 256)
	seen := make(map[string]bool)
	var eventsErr error

	var events []event
	if err := c.getEncrypted(ctx, "events.json", &events); err != nil {
		eventsErr = err
		sportzxLog.Debug("sportzx events fetch failed", "err", err)
	} else {
		for _, ev := range events {
			entry, ok := eventEntry(ev, time.Now())
			if !ok || seen[entry.result.ID] {
				continue
			}
			seen[entry.result.ID] = true
			entries = append(entries, entry)
		}
	}

	var categories []sportsCategory
	if err := c.getEncrypted(ctx, "cats/sports.json", &categories); err != nil {
		sportzxLog.Debug("sportzx sports channel fetch failed", "err", err)
		if eventsErr != nil {
			return nil, fmt.Errorf("catalog endpoints failed: %w", eventsErr)
		}
	} else {
		for _, cat := range categories {
			entry, ok := channelEntry(cat)
			if !ok || seen[entry.result.ID] {
				continue
			}
			seen[entry.result.ID] = true
			entries = append(entries, entry)
		}
	}

	if len(entries) == 0 {
		return nil, fmt.Errorf("catalog has no entries: %w", provider.ErrUpstreamChanged)
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].order != entries[j].order {
			return entries[i].order < entries[j].order
		}
		left, right := entries[i].result, entries[j].result
		if left.StartsAt.IsZero() != right.StartsAt.IsZero() {
			return !left.StartsAt.IsZero()
		}
		if !left.StartsAt.Equal(right.StartsAt) {
			return left.StartsAt.Before(right.StartsAt)
		}
		return strings.ToLower(left.Title) < strings.ToLower(right.Title)
	})
	return entries, nil
}

// eventEntry maps one scheduled event to a live search result, using the
// kickoff and end times to decide whether it is airing now.
func eventEntry(ev event, now time.Time) (liveEntry, bool) {
	id := strings.TrimSpace(string(ev.ID))
	title := strings.TrimSpace(ev.EventInfo.EventName)
	if title == "" {
		title = strings.TrimSpace(ev.Title)
	}
	if id == "" || title == "" {
		return liveEntry{}, false
	}
	group := strings.TrimSpace(ev.Cat)
	if group == "" {
		group = "Sports"
	}
	result := provider.SearchResult{
		Title:     title,
		ID:        handle(kindEvent, id),
		Type:      provider.ModeLive,
		MediaType: provider.MediaTypeLive,
		Group:     group,
		Genres:    []string{group},
		CoverURL:  firstURL(ev.EventInfo.EventBanner, ev.EventInfo.TeamAFlag, ev.Image),
	}
	start, startErr := time.Parse(eventTimeLayout, strings.TrimSpace(ev.EventInfo.StartTime))
	if startErr == nil {
		result.StartsAt = kit.LocalStartsAt(start)
		if end, endErr := time.Parse(eventTimeLayout, strings.TrimSpace(ev.EventInfo.EndTime)); endErr == nil && !end.Before(start) {
			result.EndsAt = kit.LocalStartsAt(end)
		}
		// Match Kari's guide window so the LIVE label and the section a row
		// lands in cannot disagree. A declared end time keeps long events
		// (for example cricket) airing past the default window.
		result.Live = !start.After(now) &&
			(now.Sub(start) <= provider.LiveEventMaxDuration || (!result.EndsAt.IsZero() && now.Before(result.EndsAt)))
	} else {
		result.Live = true
	}

	parts := []string{title, group, ev.Title, ev.EventInfo.TeamA, ev.EventInfo.TeamB}
	return liveEntry{
		result:   result,
		haystack: strings.ToLower(strings.Join(parts, " ")),
		order:    eventOrder(result, now),
	}, true
}

// eventOrder mirrors Kari's live guide: airing events first, then today's
// and tomorrow's upcoming events, then later events. Events without a
// parseable schedule fall into the airing or later bucket by their Live flag.
func eventOrder(result provider.SearchResult, now time.Time) int {
	if result.StartsAt.IsZero() {
		if result.Live {
			return 0
		}
		return 3
	}
	switch {
	case !result.StartsAt.After(now):
		if result.Live {
			return 0
		}
		return 3
	case result.StartsAt.Sub(now) < 24*time.Hour:
		return 1
	case result.StartsAt.Sub(now) < 48*time.Hour:
		return 2
	default:
		return 3
	}
}

// channelEntry maps one always-on sports channel group to a live result.
// Channels land in the guide's Channels section (Group "Channel"), with the
// upstream category kept as a genre so search still matches "Sports".
func channelEntry(cat sportsCategory) (liveEntry, bool) {
	id := strings.TrimSpace(string(cat.ID))
	title := strings.TrimSpace(cat.Title)
	if id == "" || title == "" {
		return liveEntry{}, false
	}
	category := strings.TrimSpace(cat.Cat)
	if category == "" {
		category = "Sports"
	}
	result := provider.SearchResult{
		Title:     title,
		ID:        handle(kindChannel, id),
		Type:      provider.ModeLive,
		MediaType: provider.MediaTypeLive,
		Live:      true,
		Group:     "Channel",
		Genres:    []string{category},
		CoverURL:  firstURL(cat.Image),
	}
	haystack := strings.ToLower(strings.Join([]string{title, category}, " "))
	return liveEntry{result: result, haystack: haystack, order: 4}, true
}

// fetchLanes reads and decrypts channels/<id>.json. A 404 means the channel
// is gone upstream, which is a no-sources answer rather than a transport fault.
func (c *Client) fetchLanes(ctx context.Context, id string) ([]channelLane, error) {
	var lanes []channelLane
	if err := c.getEncrypted(ctx, "channels/"+url.PathEscape(id)+".json", &lanes); err != nil {
		var httpErr *provider.HTTPError
		if errors.As(err, &httpErr) && httpErr.Code == http.StatusNotFound {
			return nil, fmt.Errorf("channel %q not found: %w", id, provider.ErrNoSources)
		}
		return nil, err
	}
	return lanes, nil
}

// getEncrypted fetches one endpoint, decrypts its payload, and decodes the
// JSON into dst.
func (c *Client) getEncrypted(ctx context.Context, path string, dst any) error {
	endpoint := c.baseURL + "/" + strings.TrimLeft(path, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return provider.Wrap("sportzx", "catalog", provider.KindUpstream, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return &provider.HTTPError{Code: resp.StatusCode, URL: endpoint}
	}
	body, err := httpclient.ReadCapped(resp)
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	var env envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return provider.WrapHint("sportzx", "catalog", provider.KindUpstreamChanged, "envelope is not JSON", err)
	}
	if strings.TrimSpace(env.Data) == "" {
		return provider.WrapHint("sportzx", "catalog", provider.KindUpstreamChanged, "envelope has no data", nil)
	}
	plain, err := decodePayload(env.Data)
	if err != nil {
		return fmt.Errorf("decode payload: %w", err)
	}
	if err := json.Unmarshal(plain, dst); err != nil {
		return provider.WrapHint("sportzx", "catalog", provider.KindUpstreamChanged, "decrypted payload is not expected JSON", err)
	}
	return nil
}

// laneHeaderNames are the header keys SportzX appends after a stream URL.
// They start a new field after '|' or '&'; any other '&' is part of a value.
var laneHeaderNames = []string{"user-agent", "referer", "referrer", "origin", "cookie", "authorization"}

// splitLaneLink splits a lane link into its stream URL and header segments.
// Headers are separated by '|' or '&' (for example
// "|User-Agent=…&Referer=…&Origin=…"), and only a known header name starts a
// new segment so an '&' inside a header value cannot split it.
func splitLaneLink(link string) []string {
	var parts []string
	start := 0
	for i := 0; i < len(link); i++ {
		if link[i] != '|' && link[i] != '&' {
			continue
		}
		if startsWithLaneHeader(link[i+1:]) {
			parts = append(parts, link[start:i])
			start = i + 1
		}
	}
	return append(parts, link[start:])
}

// startsWithLaneHeader reports whether rest begins with a known header name
// followed by '='.
func startsWithLaneHeader(rest string) bool {
	lower := strings.ToLower(rest)
	for _, name := range laneHeaderNames {
		if strings.HasPrefix(lower, name+"=") {
			return true
		}
	}
	return false
}

// laneHeaders carries the request headers a SportzX lane declares.
type laneHeaders struct {
	referer   string
	userAgent string
	cookie    string
	extra     map[string]string
}

// laneSource maps one channel lane to a MediaSource. It reports false for
// DRM-protected DASH lanes, embed pages, and any URL that is not directly
// playable.
func laneSource(lane channelLane) (provider.MediaSource, bool) {
	link := strings.TrimSpace(lane.Link)
	if link == "" {
		return provider.MediaSource{}, false
	}
	segments := splitLaneLink(link)
	streamURL := strings.TrimSpace(segments[0])
	if streamURL == "" || !provider.IsDirectURL(streamURL) {
		return provider.MediaSource{}, false
	}
	lower := strings.ToLower(streamURL)
	// cenc.mpd lanes are AES-encrypted DASH keyed through the app's own
	// key API; mpv cannot decrypt them, so they never reach the player.
	if strings.Contains(lower, ".mpd") || strings.Contains(lower, "/enc/") {
		return provider.MediaSource{}, false
	}

	var typ string
	switch {
	case strings.Contains(lower, ".m3u8"), strings.Contains(lower, ".m3u"), strings.Contains(lower, "playlist"):
		typ = provider.SourceTypeHLS
	case strings.Contains(lower, ".mp4"):
		typ = provider.SourceTypeMP4
	default:
		// Embed pages and unknown endpoints need a browser player.
		return provider.MediaSource{}, false
	}

	headers := parseLaneHeaders(segments[1:])
	// Content Fabric lanes carry their access token as an `authorization`
	// query parameter but reject requests unless the same token is sent as
	// the Authorization header. mpv cannot turn the query parameter into a
	// header itself, so lift it here.
	if headers.extra["Authorization"] == "" {
		if token := authorizationQueryToken(streamURL); token != "" {
			headers.extra["Authorization"] = token
		}
	}

	title := kit.Clean(lane.Title)
	height, quality := kit.NormalizeQuality(title)
	if height == 0 {
		quality = "Auto"
	}
	source := provider.MediaSource{
		URL:          streamURL,
		Quality:      quality,
		Height:       height,
		Backend:      title,
		Type:         typ,
		Referer:      headers.referer,
		UserAgent:    headers.userAgent,
		CookieHeader: headers.cookie,
	}
	if len(headers.extra) > 0 {
		source.ExtraHeaders = headers.extra
	}
	if typ == provider.SourceTypeHLS && !strings.HasSuffix(streamURLLowerPath(lower), ".m3u8") {
		// Extensionless playlists cannot be sniffed by mpv, so force the HLS
		// demuxer.
		source.ExtraArgs = []string{"--demuxer=lavf", "--demuxer-lavf-format=hls"}
	}
	return source, true
}

// parseLaneHeaders reads the "Key=Value" header segments SportzX appends to
// lane links. Referer, User-Agent and Cookie map to their dedicated fields;
// Origin, Authorization and any other header go into ExtraHeaders.
func parseLaneHeaders(params []string) laneHeaders {
	headers := laneHeaders{extra: make(map[string]string)}
	for _, param := range params {
		key, value, ok := strings.Cut(strings.TrimSpace(param), "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if key == "" || value == "" {
			continue
		}
		switch strings.ToLower(key) {
		case "referer", "referrer":
			headers.referer = value
		case "user-agent":
			headers.userAgent = value
		case "cookie":
			headers.cookie = value
		default:
			headers.extra[http.CanonicalHeaderKey(key)] = value
		}
	}
	return headers
}

// authorizationQueryToken returns the `authorization` query parameter value
// when a stream URL carries one, or an empty string otherwise.
func authorizationQueryToken(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	for key, values := range u.Query() {
		if !strings.EqualFold(key, "authorization") || len(values) == 0 {
			continue
		}
		return strings.TrimSpace(values[0])
	}
	return ""
}

// streamURLLowerPath returns the lowercased URL with query and fragment
// removed so suffix checks never match query strings.
func streamURLLowerPath(lowerURL string) string {
	if i := strings.IndexAny(lowerURL, "?#"); i >= 0 {
		return lowerURL[:i]
	}
	return lowerURL
}

// firstURL returns the first value that looks like an http(s) URL.
func firstURL(candidates ...string) string {
	for _, candidate := range candidates {
		trimmed := strings.TrimSpace(candidate)
		if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
			return trimmed
		}
	}
	return ""
}

// handle builds a SportzX handle for a channel id and kind.
func handle(kind, id string) string {
	return handlePrefix + kind + ":" + id
}

// parseHandle extracts the kind and channel id from a prefixed handle.
func parseHandle(raw string) (kind, id string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, handlePrefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(trimmed, handlePrefix)
	kind, id, found := strings.Cut(rest, ":")
	if !found {
		return "", "", false
	}
	kind = strings.TrimSpace(kind)
	id = strings.TrimSpace(id)
	if kind == "" || id == "" || (kind != kindEvent && kind != kindChannel) {
		return "", "", false
	}
	return kind, id, true
}
