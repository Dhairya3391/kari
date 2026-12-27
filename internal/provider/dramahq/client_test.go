package dramahq

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"kari/internal/provider"
)

func TestSearchFiltersAndMaps(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/v1/catalog/search") {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{"id": 93405, "mediaType": "tv", "title": "Squid Game", "year": "2021", "poster": "https://img/tv.jpg", "overview": "tv o", "genres": []string{"Drama"}, "genreIds": []int{18}},
				{"id": 2026, "mediaType": "movie", "title": "Hostage", "year": "2005", "poster": "https://img/m.jpg", "overview": "m o", "genres": []string{"Action"}},
				{"id": 195604, "anilistId": 195604, "mediaType": "anime", "isAnime": true, "subMediaType": "tv", "title": "Black Clover S2", "year": "2026", "poster": "https://img/a.jpg"},
				{"id": 999, "anilistId": 999, "mediaType": "anime", "isAnime": true, "subMediaType": "movie", "title": "Anime Movie", "year": "2024", "poster": "https://img/am.jpg"},
				{"id": 55, "mediaType": "tv", "title": "Cartoon Show", "year": "2020", "poster": "https://img/c.jpg", "genreIds": []int{16, 35}},
			},
		})
	}))
	defer srv.Close()
	c, err := NewClientWithBase(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	tv, err := c.Search(context.Background(), "squid", provider.ModeTV)
	if err != nil || len(tv) != 2 {
		t.Fatalf("tv search: %v %+v", err, tv)
	}
	if tv[0].ID != "93405" || tv[0].TMDBID != 93405 || tv[0].MediaType != provider.MediaTypeTV || tv[0].Type != provider.ModeTV {
		t.Fatalf("tv[0]: %+v", tv[0])
	}
	if tv[1].ID != "55" || tv[1].MediaType != provider.MediaTypeTV {
		t.Fatalf("tv[1]: %+v", tv[1])
	}
	mv, err := c.Search(context.Background(), "host", provider.ModeMovies)
	if err != nil || len(mv) != 1 || mv[0].ID != "2026" || mv[0].TMDBID != 2026 || mv[0].MediaType != provider.MediaTypeMovie {
		t.Fatalf("movie search: %v %+v", err, mv)
	}
	an, err := c.Search(context.Background(), "black", provider.ModeAnime)
	if err != nil || len(an) != 2 {
		t.Fatalf("anime search: %v %+v", err, an)
	}
	if an[0].AniListID != 195604 || an[0].MediaType != provider.MediaTypeAnime {
		t.Fatalf("anime item: %+v", an[0])
	}
	if an[1].AniListID != 999 || an[1].MediaType != provider.MediaTypeMovie {
		t.Fatalf("anime movie item: %+v", an[1])
	}
	cart, err := c.Search(context.Background(), "cart", provider.ModeCartoon)
	if err != nil || len(cart) != 1 || cart[0].ID != "55" || cart[0].MediaType != provider.MediaTypeTV {
		t.Fatalf("cartoon search: %v %+v", err, cart)
	}
}

func TestFetchEpisodesTVAndAnimeAndMovie(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/catalog/detail/tv/93405":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tmdbId": "93405", "slug": "squid-game",
				"seasons": []map[string]any{{"seasonNumber": 2, "episodeCount": 2}},
			})
		case "/api/v1/catalog/tv/93405/season/2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"episodes": []map[string]any{
					{"episodeNumber": 1, "seasonNumber": 2, "name": "Bread and Lottery", "watchUrl": "/watch/drama/squid-game/season-2/episode-1"},
					{"episodeNumber": 2, "seasonNumber": 2, "name": "", "watchUrl": "/watch/drama/squid-game/season-2/episode-2"},
				},
			})
		case "/api/v1/anime/episodes/195604":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"episodes": []map[string]any{
					{"episodeNumber": 1, "name": "Ep1", "seasonNumber": 1, "hasSub": true, "hasDub": true},
					{"episodeNumber": 2, "name": "", "seasonNumber": 1, "hasSub": true, "hasDub": false, "isFiller": true},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c, _ := NewClientWithBase(srv.URL)

	tvEps, err := c.FetchEpisodes(context.Background(), provider.SearchResult{ID: "93405", TMDBID: 93405, Type: provider.ModeTV, MediaType: provider.MediaTypeTV})
	if err != nil || len(tvEps) != 2 {
		t.Fatalf("tv eps: %v %+v", err, tvEps)
	}
	if tvEps[0].ID != "watch/dramahq/tv/93405/2/1" || tvEps[0].TMDBID != 93405 || tvEps[0].Title != "Bread and Lottery" {
		t.Fatalf("tv ep0: %+v", tvEps[0])
	}
	if tvEps[1].Title != "Episode 2" {
		t.Fatalf("tv ep1 title: %+v", tvEps[1])
	}

	anEps, err := c.FetchEpisodes(context.Background(), provider.SearchResult{ID: "195604", AniListID: 195604, Type: provider.ModeAnime, MediaType: provider.MediaTypeAnime})
	if err != nil || len(anEps) != 3 {
		t.Fatalf("anime eps: %v %+v", err, anEps)
	}
	if anEps[0].ID != "watch/dramahq/anime/195604/sub/1" || anEps[0].Audio != provider.AudioSub {
		t.Fatalf("anime ep0: %+v", anEps[0])
	}
	if anEps[1].ID != "watch/dramahq/anime/195604/dub/1" || anEps[1].Audio != provider.AudioDub {
		t.Fatalf("anime ep1: %+v", anEps[1])
	}
	if !anEps[2].Filler || anEps[2].Audio != provider.AudioSub {
		t.Fatalf("anime ep2: %+v", anEps[2])
	}

	mvEps, err := c.FetchEpisodes(context.Background(), provider.SearchResult{ID: "2026", TMDBID: 2026, Type: provider.ModeMovies, MediaType: provider.MediaTypeMovie, Title: "Hostage"})
	if err != nil || len(mvEps) != 1 || mvEps[0].ID != "2026" || mvEps[0].TMDBID != 2026 {
		t.Fatalf("movie eps: %v %+v", err, mvEps)
	}
}

func TestResolveWatchPageWarmPayload(t *testing.T) {
	warm := map[string]any{
		"streamUrl": "https://fallback.example/index.m3u8",
		"audioLanguageGroups": []map[string]any{
			{
				"label": "Korean", "language": "Korean", "languageCode": "ko", "isOriginal": true,
				"servers": []map[string]any{
					{
						"providerId": "moviebox", "server": "MovieBox", "format": "dash",
						"streamUrl": "/api/v1/moviebox/dash/movie%3A2026/en/index.mpd?sig=1",
						"qualities": []map[string]any{{"quality": "1080p", "url": "/api/v1/moviebox/dash/movie%3A2026/en/1080.mpd?sig=1", "height": 1080}},
					},
					{
						"providerId": "play4u", "server": "Vega", "format": "hls",
						"streamUrl": "https://vega.example/blocked.m3u8",
						"qualities": []map[string]any{{"quality": "Auto", "url": "https://vega.example/blocked.m3u8"}},
					},
					{
						"providerId": "onetouchtv", "server": "Orbit", "format": "hls",
						"streamUrl": "/api/v1/orbit/hls/x/0/master.m3u8?st=1",
						"qualities": []map[string]any{{"quality": "Auto (HD)", "url": "/api/v1/orbit/hls/x/0/master.m3u8?st=1"}},
					},
				},
			},
		},
		"subtitleTracks": []map[string]any{
			{"id": "en", "src": "/api/v1/subtitles/moviebox?url=https%3A%2F%2Fsub.example%2Fen.vtt", "language": "en", "label": "English", "default": true, "source": "MovieBox"},
			{"id": "ko", "src": "https://bhcxy.com/sub/ko.vtt", "language": "ko", "label": "Korean", "default": false, "source": "X"},
			{"id": "dup", "src": "https://bhcxy.com/sub/ko.vtt", "language": "ko", "label": "Korean", "default": false, "source": "X"},
		},
		"skipSegments": []map[string]any{{"type": "credits", "start_ms": 1000, "end_ms": 2000}},
		"providers":    []map[string]any{{"id": "moviebox", "label": "Alpha"}},
	}
	page := map[string]any{
		"kind": "movie", "mediaType": "movie", "tmdbId": "2026",
		"detail":      map[string]any{"slug": "hostage", "watchUrl": "/watch/movie/hostage"},
		"warmPayload": warm,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/catalog/detail/movie/2026":
			_ = json.NewEncoder(w).Encode(map[string]any{"slug": "hostage", "watchUrl": "/watch/movie/hostage"})
		case "/watch/movie/hostage":
			b, _ := json.Marshal(page)
			_, _ = w.Write([]byte(`<html><script id="dhq-initial-data" type="application/json">` + string(b) + `</script></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c, _ := NewClientWithBase(srv.URL)

	srcs, err := c.ResolveSource(context.Background(), "2026", provider.Episode{TMDBID: 2026})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(srcs) != 2 {
		t.Fatalf("expected 2 sources (vega skipped), got %d: %+v", len(srcs), srcs)
	}
	// moviebox dash
	if srcs[0].Type != "dash" || !strings.Contains(srcs[0].URL, "/api/v1/moviebox/dash/movie%3A2026/en/1080.mpd") {
		t.Fatalf("src0: %+v", srcs[0])
	}
	if len(srcs[0].ExtraArgs) != 2 || srcs[0].ExtraArgs[1] != "--demuxer-lavf-format=dash" {
		t.Fatalf("dash extra args: %+v", srcs[0].ExtraArgs)
	}
	if srcs[0].Referer != srv.URL+"/watch/movie/hostage" {
		t.Fatalf("referer: %q", srcs[0].Referer)
	}
	if srcs[0].SkipTimes == nil || srcs[0].SkipTimes.EdStart != 1 || srcs[0].SkipTimes.EdEnd != 2 {
		t.Fatalf("skip times: %+v", srcs[0].SkipTimes)
	}
	if len(srcs[0].Subtitles) != 2 {
		t.Fatalf("subs dedup/wrap: %+v", srcs[0].Subtitles)
	}
	if !strings.Contains(srcs[0].Subtitles[1].URL, "/api/v1/subtitles/castle?url=") {
		t.Fatalf("wrapped sub: %+v", srcs[0].Subtitles[1])
	}
	// onetouchtv hls relative
	if srcs[1].Type != provider.SourceTypeHLS || !strings.HasPrefix(srcs[1].URL, srv.URL+"/api/v1/orbit/hls/") {
		t.Fatalf("src1: %+v", srcs[1])
	}
}

func TestResolveWatchPageLockedAndMissing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/catalog/detail/movie/1":
			_ = json.NewEncoder(w).Encode(map[string]any{"slug": "x", "watchUrl": "/watch/movie/x"})
		case "/watch/movie/x":
			_, _ = w.Write([]byte(`<html><script id="dhq-initial-data" type="application/json">{"warmPayload":null,"lockedInfo":{"isLocked":true}}</script></html>`))
		case "/api/v1/catalog/detail/movie/2":
			_ = json.NewEncoder(w).Encode(map[string]any{"slug": "y", "watchUrl": "/watch/movie/y"})
		case "/watch/movie/y":
			_, _ = w.Write([]byte(`<html>no script</html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c, _ := NewClientWithBase(srv.URL)
	_, err := c.ResolveSource(context.Background(), "1", provider.Episode{TMDBID: 1})
	if !errors.Is(err, provider.ErrAudioUnavailable) {
		t.Fatalf("locked err: %v", err)
	}
	_, err = c.ResolveSource(context.Background(), "2", provider.Episode{TMDBID: 2})
	if !errors.Is(err, provider.ErrUpstreamChanged) {
		t.Fatalf("missing script err: %v", err)
	}
}

func TestResolveAnimeStreamsNDJSONAndRefreshAnd403(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/anime/streams" {
			http.NotFound(w, r)
			return
		}
		calls++
		if r.URL.Query().Get("id") == "403" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("blocked"))
			return
		}
		if r.URL.Query().Get("refresh") != "1" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write([]byte("{\"server\":\"delta\",\"sources\":[{\"url\":\"https://cdn.example/a.m3u8\",\"quality\":\"1080p\",\"audioLanguage\":\"Japanese\",\"server\":\"delta\"}],\"subtitles\":[{\"url\":\"https://sub.example/en.vtt\",\"language\":\"English\",\"langCode\":\"en\",\"label\":\"English\"}]}\n"))
		_, _ = w.Write([]byte("{\"done\":true,\"skipSegments\":[{\"type\":\"intro\",\"start_ms\":0,\"end_ms\":90000}]}\n"))
	}))
	defer srv.Close()
	c, _ := NewClientWithBase(srv.URL)

	srcs, err := c.ResolveSource(context.Background(), "195604", provider.Episode{ID: "watch/dramahq/anime/195604/sub/1", Episode: 1, Audio: provider.AudioSub})
	if err != nil {
		t.Fatalf("resolve anime: %v", err)
	}
	if len(srcs) != 1 || srcs[0].Backend != "Delta" || srcs[0].Quality != "1080p" || srcs[0].SkipTimes == nil || srcs[0].SkipTimes.OpEnd != 90 {
		t.Fatalf("anime src: %+v", srcs[0])
	}
	if len(srcs[0].Subtitles) != 1 || srcs[0].Subtitles[0].Language != "en" {
		t.Fatalf("anime subs: %+v", srcs[0].Subtitles)
	}
	if calls < 2 {
		t.Fatalf("expected refresh retry, calls=%d", calls)
	}

	_, err = c.ResolveSource(context.Background(), "403", provider.Episode{ID: "watch/dramahq/anime/403/sub/1", Episode: 1, Audio: provider.AudioSub})
	if !errors.Is(err, provider.ErrBlocked) {
		t.Fatalf("403 err: %v", err)
	}
}

func TestResolveAnimeStreamsPlainJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sources":      []map[string]any{{"url": "https://cdn.example/b.m3u8", "quality": "Auto", "audioLanguage": "Japanese", "server": "sirius"}},
			"subtitles":    []map[string]any{},
			"skipSegments": []map[string]any{},
		})
	}))
	defer srv.Close()
	c, _ := NewClientWithBase(srv.URL)
	srcs, err := c.ResolveSource(context.Background(), "1", provider.Episode{ID: "watch/dramahq/anime/1/sub/1", Episode: 1, Audio: provider.AudioSub})
	if err != nil || len(srcs) != 1 || srcs[0].Backend != "Sirius" {
		t.Fatalf("plain json: %v %+v", err, srcs)
	}
}

func TestResolveAnimeDubUnavailableWhenOnlyJapanese(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sources": []map[string]any{{"url": "https://cdn.example/ja.m3u8", "quality": "1080p", "audioLanguage": "Japanese", "server": "delta"}},
		})
	}))
	defer srv.Close()
	c, _ := NewClientWithBase(srv.URL)

	_, err := c.ResolveSource(context.Background(), "195604", provider.Episode{ID: "watch/dramahq/anime/195604/dub/1", Episode: 1, Audio: provider.AudioDub})
	if !errors.Is(err, provider.ErrAudioUnavailable) {
		t.Fatalf("expected audio unavailable, got %v", err)
	}
}
