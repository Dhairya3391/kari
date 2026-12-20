// Package moviebox implements provider.Provider for MovieBox, the shared
// backend behind the MovieBox mirror sites (movieboxonline.net,
// officialmoviebox.com, 123moviesfree.club, netnaija.film, m2box.org and
// moviebox.co).
//
// Resolution uses MovieBox's signed mobile BFF JSON API rather than HTML
// scraping: search, season listings, stream resolution and captions all come
// from the wefeed-mobile-bff endpoints. Each request carries the mobile app's
// x-tr-signature and a guest token minted through visitor-login. Playback
// streams are direct MPEG-DASH manifests or MP4 mirrors protected by the
// stream's Edge-Cache-Cookie signCookie, which is forwarded as the request
// Cookie header.
package moviebox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"kari/internal/config"
	"kari/internal/httpclient"
	"kari/internal/logging"
	"kari/internal/provider"
	"kari/internal/provider/kit"
	"kari/internal/tmdb"
)

// providerID is the stable registry identifier.
const providerID = "moviebox"

// sourceTypeDASH names the DASH container. The shared provider package
// declares no DASH constant because only this provider's demuxer quirk and
// kit's container inference need the name.
const sourceTypeDASH = "dash"

// reHeightInPath matches a resolution segment such as "/480p/" in a stream
// path, which is the only reliable height hint the API provides for DASH
// manifests.
var reHeightInPath = regexp.MustCompile(`(?i)/(\d{3,4})p(?:/|$)`)

var (
	_ provider.Provider      = (*Client)(nil)
	_ provider.EpisodeSource = (*Client)(nil)
	_ provider.Presenter     = (*Client)(nil)
)

// Client implements provider.Provider against MovieBox's mobile BFF API.
type Client struct {
	httpClient  *http.Client
	hosts       []string
	info        clientInfo
	forwardedIP string
	keyPool     *tmdb.KeyPool
	tmdbBase    string

	mu         sync.Mutex
	token      string
	matchCache map[string]string
}

// clientInfo is the device metadata sent inside X-Client-Info. BuildTag is
// filled per request; buildID stays private because the app omits it from the
// header payload.
type clientInfo struct {
	PackageName    string `json:"package_name"`
	VersionName    string `json:"version_name"`
	VersionCode    int    `json:"version_code"`
	OS             string `json:"os"`
	OSVersion      string `json:"os_version"`
	InstallChannel string `json:"install_ch"`
	DeviceID       string `json:"device_id"`
	InstallStore   string `json:"install_store"`
	GAID           string `json:"gaid"`
	Brand          string `json:"brand"`
	Model          string `json:"model"`
	SystemLanguage string `json:"system_language"`
	Net            string `json:"net"`
	Region         string `json:"region"`
	Timezone       string `json:"timezone"`
	SPCode         string `json:"sp_code"`
	PlayMode       string `json:"X-Play-Mode"`
	BuildTag       string `json:"X-Client-Build"`

	buildID string
}

// NewClient constructs the MovieBox provider against the production API host
// pool. keyPool supplies TMDB metadata for titles selected from TMDB-keyed
// providers, whose handles are TMDB IDs rather than MovieBox subject IDs.
func NewClient(keyPool *tmdb.KeyPool) (*Client, error) {
	client, err := newClient(movieBoxHosts())
	if err != nil {
		return nil, err
	}
	client.keyPool = keyPool
	return client, nil
}

// movieBoxHosts returns the ordered API hosts. It returns a fresh slice each
// call so no package-level mutable state is shared.
func movieBoxHosts() []string {
	return []string{
		config.MovieBoxAPIBase,
		config.MovieBoxAPIFallback1,
		config.MovieBoxAPIFallback2,
		config.MovieBoxAPIFallback3,
		config.MovieBoxAPIFallback4,
		config.MovieBoxAPIFallback5,
		config.MovieBoxAPIFallback6,
	}
}

// newClient builds a Client against explicit hosts so offline tests can point
// at an httptest server.
func newClient(hosts []string) (*Client, error) {
	cleaned := make([]string, 0, len(hosts))
	for _, host := range hosts {
		host = strings.TrimRight(strings.TrimSpace(host), "/")
		if host == "" {
			continue
		}
		cleaned = append(cleaned, host)
	}
	if len(cleaned) == 0 {
		return nil, fmt.Errorf("moviebox: at least one API host is required")
	}
	info, err := newClientInfo()
	if err != nil {
		return nil, fmt.Errorf("moviebox client info: %w", err)
	}
	forwardedIP, err := randomSpoofedIP()
	if err != nil {
		return nil, fmt.Errorf("moviebox client ip: %w", err)
	}
	return &Client{
		httpClient:  httpclient.New(),
		hosts:       cleaned,
		info:        info,
		forwardedIP: forwardedIP,
	}, nil
}

// newClientInfo generates a randomized Android client profile matching the
// official MovieBox app.
func newClientInfo() (clientInfo, error) {
	deviceID, err := randomHex(16)
	if err != nil {
		return clientInfo{}, err
	}
	gaid, err := randomUUID()
	if err != nil {
		return clientInfo{}, err
	}
	return clientInfo{
		PackageName:    "com.community.oneroom",
		VersionName:    "4.0.01.0813.03",
		VersionCode:    50020121,
		OS:             "android",
		OSVersion:      "13",
		InstallChannel: "ps",
		DeviceID:       deviceID,
		InstallStore:   "ps",
		GAID:           gaid,
		Brand:          "Redmi",
		Model:          "23078RKD5C",
		SystemLanguage: "en",
		Net:            "NETWORK_WIFI",
		Region:         "US",
		Timezone:       "Asia/Kolkata",
		SPCode:         "40401",
		PlayMode:       "2",
		buildID:        "TQ2A.230405.003",
	}, nil
}

// randomHex returns n random bytes encoded as lowercase hex.
func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// randomUUID formats 16 random bytes as a UUID-like string.
func randomUUID() (string, error) {
	raw, err := randomHex(16)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s-%s-%s-%s-%s", raw[0:8], raw[8:12], raw[12:16], raw[16:20], raw[20:32]), nil
}

// randomInt returns an integer in [0, max).
func randomInt(max int) (int, error) {
	if max <= 0 {
		return 0, nil
	}
	buf := make([]byte, 2)
	if _, err := rand.Read(buf); err != nil {
		return 0, err
	}
	value := int(buf[0])<<8 | int(buf[1])
	return value % max, nil
}

// randomSpoofedIP returns a random Indian-prefix IPv4 address for the
// X-Forwarded-For header the mobile app sends.
func randomSpoofedIP() (string, error) {
	prefixes := []string{
		"103.241", "49.36", "117.195", "106.198", "122.162",
		"157.32", "182.70", "103.58", "27.60", "59.90",
	}
	prefix, err := randomInt(len(prefixes))
	if err != nil {
		return "", err
	}
	third, err := randomInt(253)
	if err != nil {
		return "", err
	}
	fourth, err := randomInt(253)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s.%d.%d", prefixes[prefix], third+1, fourth+1), nil
}

// Alias implements provider.Presenter with the user-facing display name.
func (c *Client) Alias() string { return "MovieBox" }

// Name implements provider.Provider with the canonical identifier.
func (c *Client) Name() string { return providerID }

// Modes implements provider.Provider, declaring the MovieBox catalogs Kari
// serves.
func (c *Client) Modes() []provider.Mode {
	return []provider.Mode{
		{Name: provider.ModeMovies, Priority: 2},
		{Name: provider.ModeTV, Priority: 2},
	}
}

// searchRequest is the JSON body sent to the search/v2 endpoint.
type searchRequest struct {
	Keyword     string `json:"keyword"`
	Page        int    `json:"page"`
	PerPage     int    `json:"perPage"`
	PageSize    int    `json:"pageSize"`
	SubjectType int    `json:"subjectType"`
	Type        int    `json:"type"`
	Q           string `json:"q"`
}

// subject is one catalog title in a search response.
type subject struct {
	SubjectID   string `json:"subjectId"`
	SubjectType int    `json:"subjectType"`
	Title       string `json:"title"`
	Description string `json:"description"`
	ReleaseDate string `json:"releaseDate"`
	Genre       string `json:"genre"`
	Cover       struct {
		URL string `json:"url"`
	} `json:"cover"`
}

// searchGroup is one topic group in a search/v2 response.
type searchGroup struct {
	Subjects []subject `json:"subjects"`
}

// searchResponse is the search/v2 response payload.
type searchResponse struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Msg     string `json:"msg"`
	Data    struct {
		Results []searchGroup `json:"results"`
		Items   []subject     `json:"items"`
	} `json:"data"`
}

// Search queries MovieBox's catalog. Movies use subjectType 1 and TV series
// use subjectType 2.
func (c *Client) Search(ctx context.Context, query string, mode provider.ContentType) ([]provider.SearchResult, error) {
	logging.Debug("search start", "provider", providerID, "mode", mode, "query", query)
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("moviebox search: empty query")
	}
	subjectType := 0
	switch mode {
	case provider.ModeMovies:
		subjectType = 1
	case provider.ModeTV:
		subjectType = 2
	default:
		return nil, provider.ErrNoResults
	}

	body, err := c.postJSON(ctx, endpointSearch, nil, searchRequest{
		Keyword:     query,
		Page:        1,
		PerPage:     20,
		PageSize:    20,
		SubjectType: subjectType,
		Type:        subjectType,
		Q:           query,
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("moviebox search: %w", err)
	}
	var payload searchResponse
	if err := decodeJSON(body, &payload); err != nil {
		return nil, fmt.Errorf("moviebox search: %w", err)
	}
	if payload.Code != 0 {
		return nil, fmt.Errorf("moviebox search: upstream code %d: %s", payload.Code, upstreamMessage(payload.Message, payload.Msg))
	}

	items := flattenSubjects(payload)
	results := make([]provider.SearchResult, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		if item.SubjectID == "" || item.SubjectType != subjectType {
			continue
		}
		if _, dup := seen[item.SubjectID]; dup {
			continue
		}
		title := kit.Clean(item.Title)
		if title == "" {
			continue
		}
		seen[item.SubjectID] = struct{}{}
		mediaType := provider.MediaTypeMovie
		if item.SubjectType == 2 {
			mediaType = provider.MediaTypeTV
		}
		results = append(results, provider.SearchResult{
			Title:     title,
			ID:        item.SubjectID,
			Type:      mode,
			Year:      extractYear(item.ReleaseDate),
			MediaType: mediaType,
			CoverURL:  item.Cover.URL,
			Overview:  kit.Clean(item.Description),
			Genres:    splitGenres(item.Genre),
		})
	}
	if len(results) == 0 {
		return nil, provider.ErrNoResults
	}
	logging.Debug("search done", "provider", providerID, "results", len(results))
	return results, nil
}

// flattenSubjects collects subjects from search/v2 topic groups and the flat
// items fallback some edge hosts return.
func flattenSubjects(payload searchResponse) []subject {
	var items []subject
	for _, group := range payload.Data.Results {
		items = append(items, group.Subjects...)
	}
	items = append(items, payload.Data.Items...)
	return items
}

// extractYear returns the leading four-digit year from a release date.
func extractYear(date string) string {
	date = strings.TrimSpace(date)
	if len(date) < 4 {
		return ""
	}
	return date[:4]
}

// splitGenres turns the API's comma-separated genre text into clean names.
func splitGenres(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if genre := kit.Clean(part); genre != "" {
			out = append(out, genre)
		}
	}
	return out
}

// seasonEntry is one season in a season-info response.
type seasonEntry struct {
	Se    int    `json:"se"`
	MaxEp int    `json:"maxEp"`
	AllEp string `json:"allEp"`
}

// seasonResponse is the season-info response payload.
type seasonResponse struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Msg     string `json:"msg"`
	Data    struct {
		Seasons []seasonEntry `json:"seasons"`
	} `json:"data"`
}

// FetchEpisodes returns a synthetic episode for movies and the full season
// roster for TV series.
func (c *Client) FetchEpisodes(ctx context.Context, series provider.SearchResult) ([]provider.Episode, error) {
	subjectID := strings.TrimSpace(series.ID)
	if subjectID == "" {
		return nil, fmt.Errorf("moviebox episodes: empty subject id: %w", provider.ErrNoEpisodes)
	}
	if series.MediaType == provider.MediaTypeMovie {
		return []provider.Episode{{
			ID:    subjectID,
			Title: series.Title,
		}}, nil
	}

	body, err := c.getJSON(ctx, endpointSeasonInfo, map[string]string{"subjectId": subjectID}, nil)
	if err != nil {
		return nil, fmt.Errorf("moviebox episodes: %w", err)
	}
	var payload seasonResponse
	if err := decodeJSON(body, &payload); err != nil {
		return nil, fmt.Errorf("moviebox episodes: %w", err)
	}
	if payload.Code != 0 {
		return nil, fmt.Errorf("moviebox episodes: upstream code %d: %s", payload.Code, upstreamMessage(payload.Message, payload.Msg))
	}

	var episodes []provider.Episode
	for _, season := range payload.Data.Seasons {
		for _, number := range seasonEpisodeNumbers(season) {
			episodes = append(episodes, provider.Episode{
				Season:  season.Se,
				Episode: number,
				ID:      subjectID,
			})
		}
	}
	if len(episodes) == 0 {
		return nil, provider.ErrNoEpisodes
	}
	return episodes, nil
}

// seasonEpisodeNumbers expands a season's explicit allEp list or sequential
// maxEp range into sorted episode numbers.
func seasonEpisodeNumbers(season seasonEntry) []int {
	if strings.TrimSpace(season.AllEp) != "" {
		var numbers []int
		for _, part := range strings.Split(season.AllEp, ",") {
			if n, err := strconv.Atoi(strings.TrimSpace(part)); err == nil && n > 0 {
				numbers = append(numbers, n)
			}
		}
		slices.Sort(numbers)
		return slices.Compact(numbers)
	}
	if season.MaxEp <= 0 {
		return nil
	}
	numbers := make([]int, 0, season.MaxEp)
	for n := 1; n <= season.MaxEp; n++ {
		numbers = append(numbers, n)
	}
	return numbers
}

// streamItem is one stream in a play-info response.
type streamItem struct {
	ID          string `json:"id"`
	URL         string `json:"url"`
	Format      string `json:"format"`
	Resolutions string `json:"resolutions"`
	Duration    int    `json:"duration"`
	CodecName   string `json:"codecName"`
	SignCookie  string `json:"signCookie"`
}

// captionItem is one caption entry from play-info or get-ext-captions.
type captionItem struct {
	URL     string `json:"url"`
	Lan     string `json:"lan"`
	LanName string `json:"lanName"`
}

// playInfoResponse covers both play-info/v2 (streams) and legacy play-info
// (streamList).
type playInfoResponse struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Msg     string `json:"msg"`
	Data    struct {
		Streams      []streamItem  `json:"streams"`
		StreamList   []streamItem  `json:"streamList"`
		SubTitleList []captionItem `json:"subTitleList"`
	} `json:"data"`
}

// resourceItem is one mirror row in a resource/v2 response.
type resourceItem struct {
	ResourceLink string `json:"resourceLink"`
	Resolution   int    `json:"resolution"`
	CodecName    string `json:"codecName"`
	ResourceID   string `json:"resourceId"`
	SignCookie   string `json:"signCookie"`
	Se           int    `json:"se"`
	Ep           int    `json:"ep"`
	Title        string `json:"title"`
	Duration     int    `json:"duration"`
}

// resourceResponse is the resource/v2 response payload.
type resourceResponse struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Msg     string `json:"msg"`
	Data    struct {
		List []resourceItem `json:"list"`
	} `json:"data"`
}

// resolvedStream is the provider-internal stream shape shared by play-info and
// resource mirrors before mapping into provider.MediaSource.
type resolvedStream struct {
	URL         string
	ID          string
	Format      string
	Resolutions string
	Codec       string
	SignCookie  string
	Height      int
}

// ResolveSource resolves direct playback sources for a movie or episode.
func (c *Client) ResolveSource(ctx context.Context, mediaID string, episode provider.Episode) ([]provider.MediaSource, error) {
	subjectID := strings.TrimSpace(mediaID)
	if subjectID == "" {
		subjectID = strings.TrimSpace(episode.ID)
	}
	if subjectID == "" {
		return nil, fmt.Errorf("moviebox resolve: empty subject id: %w", provider.ErrNoSources)
	}
	isSeries := episode.Season > 0 || episode.Episode > 0
	subjectID = c.resolveSubjectID(ctx, subjectID, isSeries)

	streams, err := c.fetchPlayInfo(ctx, subjectID, episode, isSeries)
	if err != nil {
		logging.Debug("moviebox play-info failed", "subjectId", subjectID, "err", err)
	}
	mirrors, mirrorErr := c.fetchResourceMirrors(ctx, subjectID, episode, isSeries)
	if mirrorErr != nil {
		logging.Debug("moviebox resource mirrors failed", "subjectId", subjectID, "err", mirrorErr)
	}
	streams = append(streams, mirrors...)
	streams = dedupeStreams(streams)
	if len(streams) == 0 {
		if err != nil {
			return nil, fmt.Errorf("moviebox resolve: %w", err)
		}
		return nil, provider.ErrNoSources
	}

	resourceID := ""
	for _, stream := range streams {
		if stream.ID != "" {
			resourceID = stream.ID
			break
		}
	}
	if resourceID == "" {
		resourceID = subjectID
	}
	playCaptions := c.fetchCaptions(ctx, subjectID, resourceID, episode.Episode)
	subtitles := buildSubtitles(playCaptions)

	sources := make([]provider.MediaSource, 0, len(streams))
	for _, stream := range streams {
		height := stream.Height
		if height <= 0 {
			height = heightFromURL(stream.URL)
		}
		if height <= 0 {
			height = highestResolution(stream.Resolutions)
		}
		quality := "Auto"
		if height > 0 {
			quality = kit.QualityLabelFromHeight(height)
		}
		source := provider.MediaSource{
			URL:          stream.URL,
			Quality:      quality,
			Height:       height,
			Backend:      strings.TrimSpace(stream.Codec),
			CookieHeader: strings.TrimSpace(stream.SignCookie),
			Subtitles:    subtitles,
		}
		lowerURL := strings.ToLower(stream.URL)
		lowerFormat := strings.ToLower(strings.TrimSpace(stream.Format))
		switch {
		case strings.Contains(lowerURL, ".mpd") || lowerFormat == sourceTypeDASH:
			source.Type = sourceTypeDASH
			source.ExtraArgs = []string{"--demuxer=lavf", "--demuxer-lavf-format=dash"}
		case strings.Contains(lowerURL, ".m3u8") || lowerFormat == "hls":
			source.Type = provider.SourceTypeHLS
			if !strings.Contains(lowerURL, ".m3u8") {
				source.ExtraArgs = []string{"--demuxer=lavf", "--demuxer-lavf-format=hls"}
			}
		default:
			source.Type = provider.SourceTypeMP4
		}
		sources = append(sources, source)
	}
	sources = provider.FilterDirectSources(sources)
	if len(sources) == 0 {
		return nil, provider.ErrNoSources
	}
	return sources, nil
}

// fetchPlayInfo calls play-info/v2, then falls back to the legacy play-info
// endpoint when the primary answer is empty or fails.
func (c *Client) fetchPlayInfo(ctx context.Context, subjectID string, episode provider.Episode, isSeries bool) ([]resolvedStream, error) {
	params := map[string]string{"subjectId": subjectID}
	if isSeries {
		params["se"] = strconv.Itoa(episode.Season)
		params["ep"] = strconv.Itoa(episode.Episode)
	}
	streams, err := c.queryPlayInfo(ctx, endpointPlayInfoV2, params)
	if len(streams) == 0 {
		legacy, legacyErr := c.queryPlayInfo(ctx, endpointPlayInfo, params)
		if len(legacy) > 0 {
			return legacy, nil
		}
		if legacyErr != nil && err == nil {
			err = legacyErr
		}
	}
	return streams, err
}

// queryPlayInfo decodes one play-info endpoint response into streams.
func (c *Client) queryPlayInfo(ctx context.Context, endpoint string, params map[string]string) ([]resolvedStream, error) {
	body, err := c.getJSON(ctx, endpoint, params, nil)
	if err != nil {
		return nil, err
	}
	var payload playInfoResponse
	if err := decodeJSON(body, &payload); err != nil {
		return nil, err
	}
	if payload.Code != 0 {
		return nil, fmt.Errorf("upstream code %d: %s", payload.Code, upstreamMessage(payload.Message, payload.Msg))
	}
	items := payload.Data.Streams
	if len(items) == 0 {
		items = payload.Data.StreamList
	}
	streams := make([]resolvedStream, 0, len(items))
	for _, item := range items {
		if item.URL == "" {
			continue
		}
		streams = append(streams, resolvedStream{
			URL:         item.URL,
			ID:          item.ID,
			Format:      item.Format,
			Resolutions: item.Resolutions,
			Codec:       item.CodecName,
			SignCookie:  item.SignCookie,
		})
	}
	return streams, nil
}

// fetchResourceMirrors calls resource/v2 with isVip spoofing to collect
// additional direct mirror links.
func (c *Client) fetchResourceMirrors(ctx context.Context, subjectID string, episode provider.Episode, isSeries bool) ([]resolvedStream, error) {
	params := map[string]string{
		"subjectId":     subjectID,
		"page":          "1",
		"perPage":       "20",
		"all":           "0",
		"startPosition": "1",
		"endPosition":   "1",
		"pagerMode":     "2",
		"resolution":    "0",
		"isVip":         "true",
	}
	if isSeries {
		params["se"] = strconv.Itoa(episode.Season)
		params["epFrom"] = strconv.Itoa(episode.Episode)
		params["epTo"] = strconv.Itoa(episode.Episode)
	}
	body, err := c.getJSON(ctx, endpointResourceV2, params, nil)
	if err != nil {
		return nil, err
	}
	var payload resourceResponse
	if err := decodeJSON(body, &payload); err != nil {
		return nil, err
	}
	if payload.Code != 0 {
		return nil, fmt.Errorf("upstream code %d: %s", payload.Code, upstreamMessage(payload.Message, payload.Msg))
	}
	streams := make([]resolvedStream, 0, len(payload.Data.List))
	for _, item := range payload.Data.List {
		if item.ResourceLink == "" {
			continue
		}
		if isSeries && (item.Se != 0 || item.Ep != 0) &&
			(item.Se != episode.Season || item.Ep != episode.Episode) {
			continue
		}
		streams = append(streams, resolvedStream{
			URL:        item.ResourceLink,
			ID:         item.ResourceID,
			Codec:      item.CodecName,
			SignCookie: item.SignCookie,
			Height:     item.Resolution,
		})
	}
	return streams, nil
}

// dedupeStreams drops malformed, dummy-clip and duplicate stream URLs.
func dedupeStreams(streams []resolvedStream) []resolvedStream {
	out := make([]resolvedStream, 0, len(streams))
	seen := make(map[string]struct{}, len(streams))
	for _, stream := range streams {
		rawURL := strings.TrimSpace(stream.URL)
		if rawURL == "" || isDummyStream(rawURL) {
			continue
		}
		stream.URL = rawURL
		base := rawURL
		if i := strings.IndexByte(base, '?'); i >= 0 {
			base = base[:i]
		}
		if _, dup := seen[base]; dup {
			continue
		}
		seen[base] = struct{}{}
		out = append(out, stream)
	}
	return out
}

// isDummyStream reports whether a URL is one of MovieBox's anti-piracy
// placeholder clips instead of the real title.
func isDummyStream(rawURL string) bool {
	lower := strings.ToLower(strings.TrimSpace(rawURL))
	if lower == "" {
		return false
	}
	if strings.Contains(lower, "notice.mp4") {
		return true
	}
	if strings.Contains(lower, "macdn.aoneroom.com") && strings.Contains(lower, "/other/") {
		return true
	}
	for _, hash := range []string{
		"1c7de0bd3393702d9191801f15f88f8d",
		"9a0461bc39da389663bf3dbb17091d3f",
		"80da52722ee7de7a4303290af6783424",
		"b164fbfb4347792950bdfbfb563d39d9",
	} {
		if strings.Contains(lower, hash) {
			return true
		}
	}
	return false
}

// heightFromURL extracts a resolution from a stream path such as "/480p/".
func heightFromURL(rawURL string) int {
	match := reHeightInPath.FindStringSubmatch(rawURL)
	if len(match) < 2 {
		return 0
	}
	height, err := strconv.Atoi(match[1])
	if err != nil {
		return 0
	}
	return height
}

// highestResolution returns the largest height from a comma-separated list.
func highestResolution(raw string) int {
	highest := 0
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		part = strings.TrimSuffix(part, "p")
		height, err := strconv.Atoi(part)
		if err == nil && height > highest {
			highest = height
		}
	}
	return highest
}

// captionResponse is the get-ext-captions response payload.
type captionResponse struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    struct {
		ExtCaptions []captionItem `json:"extCaptions"`
		List        []captionItem `json:"list"`
	} `json:"data"`
}

// fetchCaptions loads external captions for a subject. Caption failures never
// fail resolution.
func (c *Client) fetchCaptions(ctx context.Context, subjectID, resourceID string, episode int) []captionItem {
	params := map[string]string{
		"resourceId": resourceID,
		"subjectId":  subjectID,
		"episode":    strconv.Itoa(episode),
	}
	body, err := c.getJSON(ctx, endpointExtCaptions, params, map[string]string{
		"User-Agent":  config.MovieBoxCaptionUserAgent,
		"X-M-Version": "11.7.0",
	})
	if err != nil {
		logging.Debug("moviebox captions failed", "subjectId", subjectID, "err", err)
		return nil
	}
	var payload captionResponse
	if err := decodeJSON(body, &payload); err != nil {
		logging.Debug("moviebox captions decode failed", "subjectId", subjectID, "err", err)
		return nil
	}
	if len(payload.Data.ExtCaptions) > 0 {
		return payload.Data.ExtCaptions
	}
	return payload.Data.List
}

// buildSubtitles filters placeholder caption URLs and normalizes language
// tags through the shared subtitle helper.
func buildSubtitles(captions []captionItem) []provider.SubtitleOption {
	raw := make([]kit.Subtitle, 0, len(captions))
	for _, caption := range captions {
		url := strings.TrimSpace(caption.URL)
		if url == "" || strings.Contains(url, "aa348f2541d13ffe") {
			continue
		}
		raw = append(raw, kit.Subtitle{
			URL:      url,
			Language: caption.Lan,
			Lang:     caption.LanName,
		})
	}
	if len(raw) == 0 {
		return nil
	}
	return kit.Subtitles(raw)
}

// upstreamMessage picks whichever upstream message field is populated.
func upstreamMessage(message, msg string) string {
	if strings.TrimSpace(message) != "" {
		return message
	}
	if strings.TrimSpace(msg) != "" {
		return msg
	}
	return "unknown error"
}
