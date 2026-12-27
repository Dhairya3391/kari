package xanime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"kari/internal/config"
	"kari/internal/httpclient"
	"kari/internal/lang"
	"kari/internal/logging"
	"kari/internal/provider"
	"kari/internal/provider/kit"
)

const providerID = "xanime"

var xLog = logging.With("component", "provider.xanime")

var (
	_ provider.Provider            = (*Client)(nil)
	_ provider.EpisodeSource       = (*Client)(nil)
	_ provider.EpisodeTitlesSource = (*Client)(nil)
	_ provider.FeatureSource       = (*Client)(nil)
	_ provider.MovieEpisodeFlow    = (*Client)(nil)
	_ provider.Presenter           = (*Client)(nil)
)

// Client implements provider.Provider for Xanime (https://xanime.me).
type Client struct {
	http    *http.Client
	baseURL string

	mu        sync.Mutex
	aniByALID map[string]string
}

// NewClient constructs the Xanime provider against production.
func NewClient() (*Client, error) {
	return NewClientWithBase(config.XanimeBase)
}

// NewClientWithBase constructs the Xanime provider against a custom base URL.
// Tests point it at an httptest server.
func NewClientWithBase(baseURL string) (*Client, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil, fmt.Errorf("xanime: empty base URL")
	}
	return &Client{
		http:      httpclient.NewWithUserAgent(config.DesktopUserAgent),
		baseURL:   baseURL,
		aniByALID: make(map[string]string),
	}, nil
}

// Name implements provider.Provider with the stable identifier.
func (c *Client) Name() string { return providerID }

// Alias implements provider.Presenter with the display name.
func (c *Client) Alias() string { return "Xanime" }

// Modes implements provider.Provider, registering Xanime for anime.
func (c *Client) Modes() []provider.Mode {
	return []provider.Mode{{Name: provider.ModeAnime, Priority: 2}}
}

// Features implements provider.FeatureSource.
func (c *Client) Features(mode provider.ContentType) provider.Features {
	if mode != provider.ModeAnime {
		return provider.Features{}
	}
	return provider.Features{AudioSelection: true}
}

// RequiresEpisodeListForMovies implements provider.MovieEpisodeFlow. Xanime
// resolves movies through the same episode handle flow as series.
func (c *Client) RequiresEpisodeListForMovies() bool { return true }

// Search finds anime titles through Xanime's catalog endpoint.
func (c *Client) Search(ctx context.Context, query string, mode provider.ContentType) ([]provider.SearchResult, error) {
	if mode != provider.ModeAnime {
		return nil, fmt.Errorf("xanime search: unsupported mode %q", mode)
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("xanime search: empty query")
	}
	xLog.Debug("search start", "query", query)

	items, err := c.searchItems(ctx, map[string]any{"word": query, "page": 1, "size": 50})
	if err != nil {
		return nil, fmt.Errorf("xanime search: %w", err)
	}
	results := make([]provider.SearchResult, 0, len(items))
	for _, item := range items {
		data := item.Data
		aniID := strings.TrimSpace(data.AniID)
		title := pickTitle(data.TitleEng, data.Title, data.TitleJP)
		if aniID == "" || title == "" {
			continue
		}
		mediaType := provider.MediaTypeAnime
		if isMovie(data.MetaType) {
			mediaType = provider.MediaTypeMovie
		}
		result := provider.SearchResult{
			Title:     title,
			ID:        aniID,
			Type:      provider.ModeAnime,
			MediaType: mediaType,
			Year:      yearString(data.MetaYear),
			AniListID: atoi(data.ALID),
			MALID:     atoi(data.MALID),
			CoverURL:  absoluteURL(c.baseURL, data.CoverURL),
			Overview:  strings.TrimSpace(data.FilmDesc),
			Genres:    data.MetaGenre,
		}
		if result.AniListID > 0 {
			c.cacheAniID(strconv.Itoa(result.AniListID), aniID)
		}
		results = append(results, result)
	}
	if len(results) == 0 {
		return nil, provider.ErrNoResults
	}
	xLog.Debug("search done", "query", query, "results", len(results))
	return results, nil
}

// FetchEpisodes lists a title's episodes, emitting one row per audio track the
// catalog declares for that episode.
func (c *Client) FetchEpisodes(ctx context.Context, series provider.SearchResult) ([]provider.Episode, error) {
	aniID, err := c.aniIDForSeries(ctx, series)
	if err != nil {
		return nil, fmt.Errorf("xanime episodes: %w", err)
	}
	xLog.Debug("fetch episodes start", "aniID", aniID)

	items, err := c.fetchAllEpisodes(ctx, aniID)
	if err != nil {
		return nil, fmt.Errorf("xanime episodes: %w", err)
	}
	if len(items) == 0 {
		return nil, provider.ErrNoEpisodes
	}
	season := kit.ParseSeason(series.Title)
	if season <= 0 {
		season = 1
	}
	out := make([]provider.Episode, 0, len(items)*2)
	for _, item := range items {
		data := item.Data
		epID := strings.TrimSpace(data.EpID)
		number := data.EpIndex
		if epID == "" || number <= 0 {
			continue
		}
		title := strings.TrimSpace(data.EpTitle)
		if title == "" {
			title = fmt.Sprintf("Episode %d", number)
		}
		for _, audio := range audioTracks(data.Sources) {
			out = append(out, provider.Episode{
				Title:   title,
				ID:      fmt.Sprintf("watch/%s/%s/%s/%s/%d", providerID, aniID, epID, audio, number),
				Episode: number,
				Season:  season,
				Audio:   audio,
			})
		}
	}
	if len(out) == 0 {
		return nil, provider.ErrNoEpisodes
	}
	xLog.Debug("fetch episodes done", "aniID", aniID, "count", len(out))
	return out, nil
}

// FetchEpisodeTitles implements provider.EpisodeTitlesSource using the same
// episode roster FetchEpisodes returns.
func (c *Client) FetchEpisodeTitles(ctx context.Context, series provider.SearchResult) (map[int]string, error) {
	episodes, err := c.FetchEpisodes(ctx, series)
	if err != nil {
		return nil, err
	}
	titles := make(map[int]string, len(episodes))
	for _, ep := range episodes {
		if title := strings.TrimSpace(ep.Title); title != "" {
			titles[ep.Episode] = title
		}
	}
	return titles, nil
}

// ResolveSource resolves one episode to directly playable HLS streams.
func (c *Client) ResolveSource(ctx context.Context, mediaID string, episode provider.Episode) ([]provider.MediaSource, error) {
	aniID, epID, audio, number, err := c.resolveHandle(ctx, mediaID, episode)
	if err != nil {
		return nil, fmt.Errorf("xanime resolve: %w", err)
	}
	if audio != provider.AudioDub {
		audio = provider.AudioSub
	}
	xLog.Debug("resolve start", "aniID", aniID, "epID", epID, "episode", number, "audio", audio)

	detail, err := c.fetchEpisodeDetail(ctx, epID)
	if err != nil {
		return nil, fmt.Errorf("xanime resolve: %w", err)
	}
	sources := make([]provider.MediaSource, 0, len(detail.Data.Sources))
	for _, node := range detail.Data.Sources {
		src := node.Data
		if !strings.EqualFold(strings.TrimSpace(src.SrcType), audio) {
			continue
		}
		rawURL := strings.TrimSpace(src.SouPath)
		if rawURL == "" {
			continue
		}
		typ := streamType(rawURL)
		subs := subtitleOptions(src.Track)
		subType := ""
		if len(subs) > 0 {
			subType = provider.SubTypeSoft
		}
		track := provider.TrackSub
		if audio == provider.AudioDub {
			track = provider.TrackDub
		}
		sources = append(sources, provider.MediaSource{
			URL:       rawURL,
			Quality:   kit.QualityLabel("", typ),
			Backend:   strings.TrimSpace(src.SrcName),
			Referer:   config.XanimeReferer,
			Type:      typ,
			UserAgent: config.DesktopUserAgent,
			Subtitles: subs,
			Audio:     provider.AudioInfo{Track: track},
			SubType:   subType,
			SkipTimes: skipTimes(src.Jump),
		})
	}
	sources = provider.FilterDirectSources(kit.DedupeSources(sources))
	if len(sources) > 0 {
		xLog.Debug("resolve done", "aniID", aniID, "epID", epID, "count", len(sources))
		return sources, nil
	}
	for _, node := range detail.Data.Sources {
		if strings.TrimSpace(node.Data.SouPath) != "" {
			return nil, fmt.Errorf("xanime resolve: no %s stream: %w", audio, provider.ErrAudioUnavailable)
		}
	}
	return nil, provider.ErrNoSources
}

func (c *Client) resolveHandle(ctx context.Context, mediaID string, episode provider.Episode) (aniID, epID, audio string, number int, err error) {
	if parts := strings.Split(strings.TrimSpace(episode.ID), "/"); len(parts) >= 6 && parts[0] == "watch" && parts[1] == providerID {
		aniID = strings.TrimSpace(parts[2])
		epID = strings.TrimSpace(parts[3])
		audio = strings.ToLower(strings.TrimSpace(parts[4]))
		number = atoi(parts[5])
		if number <= 0 {
			number = episode.Episode
		}
		if aniID != "" && epID != "" && number > 0 {
			return aniID, epID, audio, number, nil
		}
	}

	number = episode.Episode
	audio = strings.ToLower(strings.TrimSpace(episode.Audio))
	if audio != provider.AudioDub {
		audio = provider.AudioSub
	}
	aniID, err = c.aniIDForMedia(ctx, mediaID)
	if err != nil {
		return "", "", "", 0, err
	}
	epID, err = c.findEpisodeID(ctx, aniID, number, audio)
	if err != nil {
		return "", "", "", 0, err
	}
	return aniID, epID, audio, number, nil
}

func (c *Client) aniIDForSeries(ctx context.Context, series provider.SearchResult) (string, error) {
	origin := strings.TrimSpace(series.Provider)
	if origin == "" || strings.EqualFold(origin, providerID) {
		if id := strings.TrimSpace(series.ID); id != "" {
			return id, nil
		}
	}
	if series.AniListID > 0 {
		return c.resolveAniIDByALID(ctx, strconv.Itoa(series.AniListID), series.Title)
	}
	id := strings.TrimSpace(series.ID)
	if id != "" {
		aniID, err := c.resolveAniIDByALID(ctx, id, series.Title)
		if err == nil {
			return aniID, nil
		}
		if !errors.Is(err, provider.ErrNoMatch) {
			return "", err
		}
	}
	if title := strings.TrimSpace(series.Title); title != "" {
		return c.findAniIDByTitle(ctx, title, series.MediaType)
	}
	return "", fmt.Errorf("missing series id")
}

func (c *Client) aniIDForMedia(ctx context.Context, mediaID string) (string, error) {
	mediaID = strings.TrimSpace(mediaID)
	if mediaID == "" {
		return "", fmt.Errorf("missing media id")
	}
	if aniID := c.cachedAniID(mediaID); aniID != "" {
		return aniID, nil
	}
	// Cross-provider anime routes pass AniList ID as mediaID.
	aniID, err := c.resolveAniIDByALID(ctx, mediaID, "")
	if err == nil {
		return aniID, nil
	}
	return "", err
}

func (c *Client) resolveAniIDByALID(ctx context.Context, alID, title string) (string, error) {
	alID = strings.TrimSpace(alID)
	if alID == "" {
		return "", fmt.Errorf("missing AniList id")
	}
	if aniID := c.cachedAniID(alID); aniID != "" {
		return aniID, nil
	}
	n, err := strconv.Atoi(alID)
	if err != nil || n <= 0 {
		return "", fmt.Errorf("invalid AniList id %q", alID)
	}
	items, err := c.searchItems(ctx, map[string]any{"al_id": alID, "page": 1, "size": 10})
	if err == nil {
		for _, item := range items {
			aniID := strings.TrimSpace(item.Data.AniID)
			if aniID == "" {
				continue
			}
			if strings.TrimSpace(item.Data.ALID) == alID || len(items) == 1 {
				c.cacheAniID(alID, aniID)
				return aniID, nil
			}
		}
	}
	if strings.TrimSpace(title) != "" {
		aniID, findErr := c.findAniIDByTitle(ctx, title, "")
		if findErr == nil {
			c.cacheAniID(alID, aniID)
			return aniID, nil
		}
	}
	if err != nil {
		return "", err
	}
	return "", fmt.Errorf("no Xanime match for AniList id %s: %w", alID, provider.ErrNoMatch)
}

func (c *Client) findAniIDByTitle(ctx context.Context, title, mediaType string) (string, error) {
	items, err := c.searchItems(ctx, map[string]any{"word": title, "page": 1, "size": 25})
	if err != nil {
		return "", fmt.Errorf("map title %q: %w", title, err)
	}
	want := kit.CanonicalTitle(title)
	var fallback string
	for _, item := range items {
		aniID := strings.TrimSpace(item.Data.AniID)
		if aniID == "" {
			continue
		}
		candidate := pickTitle(item.Data.TitleEng, item.Data.Title, item.Data.TitleJP)
		if kit.CanonicalTitle(candidate) != want {
			continue
		}
		mt := provider.MediaTypeAnime
		if isMovie(item.Data.MetaType) {
			mt = provider.MediaTypeMovie
		}
		if mediaType == "" || mediaType == mt {
			return aniID, nil
		}
		if fallback == "" {
			fallback = aniID
		}
	}
	if fallback != "" {
		return fallback, nil
	}
	return "", fmt.Errorf("no Xanime match for %q: %w", title, provider.ErrNoMatch)
}

const maxEpisodePages = 200

func (c *Client) findEpisodeID(ctx context.Context, aniID string, number int, audio string) (string, error) {
	page := 1
	var fallback string
	for {
		resp, err := c.fetchEpisodePage(ctx, aniID, page)
		if err != nil {
			return "", err
		}
		for _, item := range resp.Items {
			if item.Data.EpIndex != number {
				continue
			}
			epID := strings.TrimSpace(item.Data.EpID)
			if epID == "" {
				continue
			}
			if audio == "" || hasAudio(item.Data.Sources, audio) {
				return epID, nil
			}
			if fallback == "" {
				fallback = epID
			}
		}
		if resp.Paging.Next <= 0 || resp.Paging.Next <= page || len(resp.Items) == 0 || page >= maxEpisodePages {
			break
		}
		if resp.Paging.Pages > 0 && page >= resp.Paging.Pages {
			break
		}
		page = resp.Paging.Next
	}
	if fallback != "" {
		return fallback, nil
	}
	return "", fmt.Errorf("episode %d not found: %w", number, provider.ErrNoEpisodes)
}

func (c *Client) fetchAllEpisodes(ctx context.Context, aniID string) ([]episodeItem, error) {
	var all []episodeItem
	page := 1
	for {
		resp, err := c.fetchEpisodePage(ctx, aniID, page)
		if err != nil {
			return nil, err
		}
		all = append(all, resp.Items...)
		if resp.Paging.Next <= 0 || resp.Paging.Next <= page || len(resp.Items) == 0 || page >= maxEpisodePages {
			break
		}
		if resp.Paging.Pages > 0 && page >= resp.Paging.Pages {
			break
		}
		page = resp.Paging.Next
	}
	return all, nil
}

func (c *Client) fetchEpisodePage(ctx context.Context, aniID string, page int) (episodeListData, error) {
	var resp episodeListResponse
	err := c.gql(ctx, episodeListQuery, map[string]any{
		"select": map[string]any{"ani_id": aniID, "init": 50, "size": 50, "page": page},
	}, &resp.Data)
	if err != nil {
		return episodeListData{}, err
	}
	return resp.Data.GetQ01, nil
}

func (c *Client) fetchEpisodeDetail(ctx context.Context, epID string) (episodeDetail, error) {
	var resp episodeDetailResponse
	err := c.gql(ctx, episodeDetailQuery, map[string]any{
		"select": map[string]any{"id": epID},
	}, &resp.Data)
	if err != nil {
		return episodeDetail{}, err
	}
	if strings.TrimSpace(resp.Data.GetQ07.Data.EpID) == "" {
		return episodeDetail{}, provider.ErrNoEpisodes
	}
	return resp.Data.GetQ07, nil
}

func (c *Client) searchItems(ctx context.Context, selectVars map[string]any) ([]searchItem, error) {
	var resp searchResponse
	if err := c.gql(ctx, searchQuery, map[string]any{"select": selectVars}, &resp.Data); err != nil {
		return nil, err
	}
	return resp.Data.GetQ27.Items, nil
}

func (c *Client) gql(ctx context.Context, query string, variables map[string]any, out any) error {
	payload := map[string]any{"query": query, "variables": variables}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/z2/", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Referer", config.XanimeReferer)
	req.Header.Set("Origin", strings.TrimRight(config.XanimeReferer, "/"))
	req.Header.Set("User-Agent", config.DesktopUserAgent)

	res, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("request: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return &provider.HTTPError{Code: res.StatusCode, URL: c.baseURL + "/z2/"}
	}
	respBody, err := httpclient.ReadCapped(res)
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	var envelope gqlEnvelope
	if err := json.Unmarshal(respBody, &envelope); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	if len(envelope.Errors) > 0 {
		msg := strings.TrimSpace(envelope.Errors[0].Message)
		if msg == "" {
			msg = "graphql error"
		}
		return fmt.Errorf("xanime api: %s", msg)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(envelope.Data, out); err != nil {
		return fmt.Errorf("decode data: %w", err)
	}
	return nil
}

func (c *Client) cacheAniID(alID, aniID string) {
	alID = strings.TrimSpace(alID)
	aniID = strings.TrimSpace(aniID)
	if alID == "" || aniID == "" {
		return
	}
	c.mu.Lock()
	c.aniByALID[alID] = aniID
	c.mu.Unlock()
}

func (c *Client) cachedAniID(alID string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.aniByALID[strings.TrimSpace(alID)]
}

func audioTracks(nodes []sourceNodeMini) []string {
	seen := map[string]bool{}
	var out []string
	for _, node := range nodes {
		t := strings.ToLower(strings.TrimSpace(node.Data.SrcType))
		switch t {
		case provider.AudioDub, provider.AudioSub:
			if !seen[t] {
				seen[t] = true
				out = append(out, t)
			}
		}
	}
	if len(out) == 0 {
		out = append(out, provider.AudioSub)
	}
	return out
}

func hasAudio(nodes []sourceNodeMini, audio string) bool {
	audio = strings.ToLower(strings.TrimSpace(audio))
	for _, node := range nodes {
		t := strings.ToLower(strings.TrimSpace(node.Data.SrcType))
		if audio == "" && t != "" {
			return true
		}
		if t == audio {
			return true
		}
	}
	return false
}

func subtitleOptions(tracks []trackItem) []provider.SubtitleOption {
	out := make([]provider.SubtitleOption, 0, len(tracks))
	seen := map[string]struct{}{}
	for _, t := range tracks {
		kind := strings.ToLower(strings.TrimSpace(t.Kind))
		if kind == "thumbnails" {
			continue
		}
		u := strings.TrimSpace(t.TrackPath)
		if u == "" {
			continue
		}
		lower := strings.ToLower(u)
		if strings.Contains(lower, "thumbnail") {
			continue
		}
		label := strings.TrimSpace(t.Label)
		code := lang.FromCodeOrLabel(label, label)
		if code == "" {
			code = "und"
		}
		key := code + "\x00" + u
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, provider.SubtitleOption{
			URL:      u,
			Language: code,
			Default:  t.Default,
		})
	}
	return out
}

func skipTimes(jump *jumpData) *provider.SkipTimes {
	if jump == nil {
		return nil
	}
	out := &provider.SkipTimes{OpStart: -1, OpEnd: -1, EdStart: -1, EdEnd: -1, RecapStart: -1, RecapEnd: -1, PreviewStart: -1, PreviewEnd: -1}
	if jump.Intro != nil && jump.Intro.Start != nil && jump.Intro.End != nil && *jump.Intro.End > *jump.Intro.Start {
		out.OpStart = *jump.Intro.Start
		out.OpEnd = *jump.Intro.End
	}
	if jump.Outro != nil && jump.Outro.Start != nil && jump.Outro.End != nil && *jump.Outro.End > *jump.Outro.Start {
		out.EdStart = *jump.Outro.Start
		out.EdEnd = *jump.Outro.End
	}
	if !out.HasSegments() {
		return nil
	}
	return out
}

func streamType(rawURL string) string {
	lower := strings.ToLower(strings.TrimSpace(rawURL))
	if strings.Contains(lower, ".m3u8") || strings.Contains(lower, "mpegurl") {
		return provider.SourceTypeHLS
	}
	if kit.IsMp4URL(rawURL) {
		return provider.SourceTypeMP4
	}
	return provider.SourceTypeHLS
}

func pickTitle(values ...string) string {
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v != "" {
			return v
		}
	}
	return ""
}

func isMovie(types []string) bool {
	for _, t := range types {
		if strings.EqualFold(strings.TrimSpace(t), "MOVIE") {
			return true
		}
	}
	return false
}

func atoi(s string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(s))
	return n
}

func yearString(v any) string {
	switch n := v.(type) {
	case float64:
		if n > 0 {
			return strconv.Itoa(int(n))
		}
	case string:
		n = strings.TrimSpace(n)
		if n != "" {
			return n
		}
	}
	return ""
}

func absoluteURL(base, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	if strings.HasPrefix(ref, "http://") || strings.HasPrefix(ref, "https://") {
		return ref
	}
	if strings.HasPrefix(ref, "/") {
		return strings.TrimRight(base, "/") + ref
	}
	return strings.TrimRight(base, "/") + "/" + ref
}

const searchQuery = `query get_q27($select: SearchAnime_Select) {
  get_q27(select: $select) {
    paging { total page size }
    items {
      id
      data {
        ani_id ani_id_mal al_id info_title info_title_eng info_title_jpn aniPath urlCover600
        info_meta_type info_meta_year ep_total info_sou_types info_filmdesc info_meta_genre
      }
    }
  }
}`

const episodeListQuery = `query get_q01($select: AnimesEpisodesList_Select) {
  get_q01(select: $select) {
    paging { total pages page init size skip limit prev next }
    items {
      id
      data {
        ani_id ep_id ep_index ep_sub_index ep_title epPath
        sourcesNode_list { id data { sou_id src_type src_server } }
      }
    }
  }
}`

const episodeDetailQuery = `query get_q07($select: Episodes_Select) {
  get_q07(select: $select) {
    id
    data {
      ani_id ep_id ep_index ep_sub_index ep_title epPath
      sourcesNode_list {
        id
        data { ani_id ep_id sou_id src_name src_server src_type souPath status is_new
          track { label kind default local trackPath }
          jump { intro { start end } outro { start end } }
          m3u8_lists { name iframe }
        }
      }
    }
  }
}`

type gqlEnvelope struct {
	Data   json.RawMessage `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

type searchResponse struct {
	Data struct {
		GetQ27 struct {
			Items []searchItem `json:"items"`
		} `json:"get_q27"`
	} `json:"data"`
}

type searchItem struct {
	ID   string     `json:"id"`
	Data searchData `json:"data"`
}

type searchData struct {
	AniID     string   `json:"ani_id"`
	MALID     string   `json:"ani_id_mal"`
	ALID      string   `json:"al_id"`
	Title     string   `json:"info_title"`
	TitleEng  string   `json:"info_title_eng"`
	TitleJP   string   `json:"info_title_jpn"`
	Slug      string   `json:"info_slug"`
	AniPath   string   `json:"aniPath"`
	CoverURL  string   `json:"urlCover600"`
	MetaType  []string `json:"info_meta_type"`
	MetaYear  any      `json:"info_meta_year"`
	MetaGenre []string `json:"info_meta_genre"`
	FilmDesc  string   `json:"info_filmdesc"`
}

type episodeListResponse struct {
	Data struct {
		GetQ01 episodeListData `json:"get_q01"`
	} `json:"data"`
}

type episodeListData struct {
	Paging pagingInfo    `json:"paging"`
	Items  []episodeItem `json:"items"`
}

type pagingInfo struct {
	Total int `json:"total"`
	Pages int `json:"pages"`
	Page  int `json:"page"`
	Next  int `json:"next"`
}

type episodeItem struct {
	ID   string      `json:"id"`
	Data episodeData `json:"data"`
}

type episodeData struct {
	AniID   string           `json:"ani_id"`
	EpID    string           `json:"ep_id"`
	EpIndex int              `json:"ep_index"`
	EpTitle string           `json:"ep_title"`
	EpPath  string           `json:"epPath"`
	Sources []sourceNodeMini `json:"sourcesNode_list"`
}

type sourceNodeMini struct {
	ID   string         `json:"id"`
	Data sourceMiniData `json:"data"`
}

type sourceMiniData struct {
	SouID     string `json:"sou_id"`
	SrcType   string `json:"src_type"`
	SrcServer any    `json:"src_server"`
}

type episodeDetailResponse struct {
	Data struct {
		GetQ07 episodeDetail `json:"get_q07"`
	} `json:"data"`
}

type episodeDetail struct {
	ID   string            `json:"id"`
	Data episodeDetailData `json:"data"`
}

type episodeDetailData struct {
	AniID   string           `json:"ani_id"`
	EpID    string           `json:"ep_id"`
	EpIndex int              `json:"ep_index"`
	EpTitle string           `json:"ep_title"`
	EpPath  string           `json:"epPath"`
	Sources []sourceNodeFull `json:"sourcesNode_list"`
}

type sourceNodeFull struct {
	ID   string         `json:"id"`
	Data sourceFullData `json:"data"`
}

type sourceFullData struct {
	AniID   string      `json:"ani_id"`
	EpID    string      `json:"ep_id"`
	SouID   string      `json:"sou_id"`
	SrcName string      `json:"src_name"`
	SrcType string      `json:"src_type"`
	SouPath string      `json:"souPath"`
	Track   []trackItem `json:"track"`
	Jump    *jumpData   `json:"jump"`
}

type trackItem struct {
	Label     string `json:"label"`
	Kind      string `json:"kind"`
	Default   bool   `json:"default"`
	Local     string `json:"local"`
	TrackPath string `json:"trackPath"`
}

type jumpData struct {
	Intro *jumpBound `json:"intro"`
	Outro *jumpBound `json:"outro"`
}

type jumpBound struct {
	Start *float64 `json:"start"`
	End   *float64 `json:"end"`
}
