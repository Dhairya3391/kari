package anivault

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"kari/internal/config"
	"kari/internal/provider"
)

func proxyHLS(target, referer string) string {
	values := url.Values{}
	values.Set("url", target)
	values.Set("ref", referer)
	return "https://api.anivault.co/api/proxy/hls?" + values.Encode()
}

func proxyVideo(target, referer string) string {
	values := url.Values{}
	values.Set("url", target)
	values.Set("ref", referer)
	return "https://api.anivault.co/api/proxy/video?" + values.Encode()
}

func proxySubtitle(target, referer string) string {
	values := url.Values{}
	values.Set("url", target)
	values.Set("ref", referer)
	return "https://api.anivault.co/api/proxy/subtitle?" + values.Encode()
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func newAniVaultFixture(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()

	mux.HandleFunc("/graphql", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "search") {
			writeJSON(w, http.StatusOK, map[string]any{
				"data": map[string]any{
					"Page": map[string]any{
						"media": []any{
							map[string]any{
								"id":         154587,
								"idMal":      52991,
								"title":      map[string]string{"romaji": "Sousou no Frieren", "english": "Frieren: Beyond Journey's End", "userPreferred": "Frieren: Beyond Journey's End"},
								"seasonYear": 2023,
								"format":     "TV",
							},
						},
					},
				},
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"data": map[string]any{
				"Media": map[string]any{
					"id":         154587,
					"idMal":      52991,
					"title":      map[string]string{"romaji": "Sousou no Frieren", "english": "Frieren: Beyond Journey's End"},
					"seasonYear": 2023,
					"format":     "TV",
				},
			},
		})
	})

	mux.HandleFunc("/api/search_suggest.php", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Referer"); got != config.AniVaultReferer {
			t.Errorf("search Referer = %q, want %q", got, config.AniVaultReferer)
		}
		query := strings.TrimSpace(r.URL.Query().Get("q"))
		items := make([]any, 0)
		if query == "Frieren" || query == "Frieren: Beyond Journey's End" {
			items = append(items, map[string]any{
				"shortId": "26178",
				"title":   "Frieren: Beyond Journey's End",
				"type":    "TV",
				"year":    nil,
				"image":   "https://cdn.hoshika.app/covers/anime/26178.webp",
			})
		}
		writeJSON(w, http.StatusOK, items)
	})

	mux.HandleFunc("/api/hoshika/anime/", func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/api/hoshika/anime/") {
		case "26178":
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": true,
				"data": map[string]any{
					"shortId":  "26178",
					"title":    "Frieren: Beyond Journey's End",
					"type":     "TV",
					"episodes": 55,
					"year":     2023,
				},
			})
		case "26178/episodes":
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": true,
				"data": []any{
					map[string]any{"number": 1, "title": "The Journey's End", "filler": false},
					map[string]any{"number": 2, "title": "It Didn't Have to Be Magic...", "filler": true},
				},
				"total": 55,
			})
		case "555102":
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": true,
				"data": map[string]any{
					"shortId":  "555102",
					"title":    "One Piece: The Movie",
					"type":     "MOVIE",
					"episodes": 1,
				},
			})
		case "555102/episodes":
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":    false,
				"error": "Hoshika episodes unavailable.",
			})
		default:
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "Anime not found."})
		}
	})

	mux.HandleFunc("/api/mapped_provider_stream.php", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("hoshikaId") == "998" {
			http.Error(w, "upstream unavailable", http.StatusInternalServerError)
			return
		}
		if query.Get("hoshikaId") == "999" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "No dub stream available for this episode."})
			return
		}
		if query.Get("hoshikaId") != "26178" || query.Get("ep") != "1" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		switch query.Get("source") {
		case "megaplay":
			writeJSON(w, http.StatusOK, map[string]any{
				"source":       "megaplay",
				"server":       "MegaPlay Direct",
				"playbackMode": "hls",
				"m3u8":         proxyHLS("https://fetch1.nexabloom.top/anime/x/master.m3u8", "https://megaplay.buzz/"),
				"subtitles": []any{
					map[string]any{
						"url":     proxySubtitle("https://mjmff.mysubsplay.com/anime/x/subtitles/eng-2.vtt", "https://megaplay.buzz/"),
						"lang":    "English",
						"default": true,
					},
					map[string]any{
						"url":     proxySubtitle("https://yaf6t.emeralddrift.world/anime/x/preview/thumbnails.vtt", "https://megaplay.buzz/"),
						"lang":    "Unknown",
						"default": false,
					},
				},
				"intro": map[string]any{"start": 0, "end": 89},
				"outro": map[string]any{"start": 1460, "end": 1549},
			})
		case "zokoanime":
			zokoReferer := "https://zokoanime.video/stream/mal/52991/1/sub"
			writeJSON(w, http.StatusOK, map[string]any{
				"source":       "zokoanime",
				"server":       "ZokoAnime",
				"playbackMode": "hls",
				"m3u8":         proxyHLS("https://hls.dramahot.top/p/x/master.m3u8?v=c5", zokoReferer),
				"subtitles": []any{
					map[string]any{
						"lang":    "en",
						"label":   "English",
						"default": true,
						"url":     proxySubtitle("https://hls.dramahot.top/v/x/subs/en.vtt", zokoReferer),
					},
				},
			})
		default:
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		}
	})

	mux.HandleFunc("/api/direct_stream.php", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("hoshikaId") == "999" || query.Get("hoshikaId") == "998" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "No direct MP4 stream available from the selected provider."})
			return
		}
		if query.Get("hoshikaId") != "26178" || query.Get("ep") != "1" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		switch query.Get("server") {
		case "hydrax":
			writeJSON(w, http.StatusOK, map[string]any{
				"source":       "directmp4",
				"server":       "Hydrax",
				"playbackMode": "mp4",
				"mp4":          "https://n9netailz.babastream.top/tqkKBChRA.mp4",
			})
		case "alibaba":
			writeJSON(w, http.StatusNotFound, map[string]any{
				"error":            "No direct MP4 stream available from the selected provider.",
				"provider":         "alibaba",
				"availableServers": []string{"hydrax"},
			})
		default:
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		}
	})

	mux.HandleFunc("/api/reanime_stream.php", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("hoshikaId") == "999" || query.Get("hoshikaId") == "998" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "No dub stream available on reanime."})
			return
		}
		if query.Get("hoshikaId") != "26178" || query.Get("ep") != "1" || query.Get("anime") != "0" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"servers": []any{map[string]string{"name": "HD-2", "type": "sub"}},
			"m3u8":    proxyHLS("https://fetch8.flixcloud.cc/_v8/x/master.m3u8", "https://flixcloud.cc/"),
			"server":  "HD-2",
			"subtitles": []any{
				map[string]any{
					"lang":    "English (Full Subtitles [9volt])",
					"url":     proxySubtitle("https://fernbucket.cc/subtitles/x/x_eng_3.ass", "https://flixcloud.cc/"),
					"default": true,
				},
			},
			"intro": map[string]any{"start": 0, "end": 90, "title": "Opening"},
			"outro": map[string]any{"start": 1459, "end": 1549, "title": "Ending"},
		})
	})

	mux.HandleFunc("/api/animeheaven_stream.php", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("hoshikaId") == "999" || query.Get("hoshikaId") == "998" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "No dub stream available on animeheaven."})
			return
		}
		if query.Get("hoshikaId") != "26178" || query.Get("ep") != "1" || query.Get("anime") != "0" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"servers": []string{"AnimeHeaven"},
			"mp4": proxyVideo(
				"https://cx.animeheaven.me/video.mp4?token=abc&sig=def",
				"https://animeheaven.me/anime.php?ak2gr",
			),
			"server":    "AnimeHeaven",
			"qualities": []any{},
		})
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func newFixtureClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	c, err := NewClientWithBases(srv.URL, srv.URL+"/graphql")
	if err != nil {
		t.Fatalf("NewClientWithBases: %v", err)
	}
	return c
}

func sourceByBackend(t *testing.T, sources []provider.MediaSource, backend string) provider.MediaSource {
	t.Helper()
	for _, source := range sources {
		if source.Backend == backend {
			return source
		}
	}
	t.Fatalf("no source with backend %q in %d sources", backend, len(sources))
	return provider.MediaSource{}
}

func TestSearchEnrichesAniList(t *testing.T) {
	srv := newAniVaultFixture(t)
	c := newFixtureClient(t, srv)

	results, err := c.Search(context.Background(), "Frieren", provider.ModeAnime)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	got := results[0]
	if got.Title != "Frieren: Beyond Journey's End" || got.ID != "26178" {
		t.Errorf("result = %+v", got)
	}
	if got.AniListID != 154587 || got.MALID != 52991 {
		t.Errorf("AniListID/MALID = %d/%d, want 154587/52991", got.AniListID, got.MALID)
	}
	if got.Year != "2023" {
		t.Errorf("Year = %q, want 2023", got.Year)
	}
	if got.Type != provider.ModeAnime || got.MediaType != provider.MediaTypeAnime {
		t.Errorf("Type/MediaType = %q/%q", got.Type, got.MediaType)
	}
	if got.CoverURL != "https://cdn.hoshika.app/covers/anime/26178.webp" {
		t.Errorf("CoverURL = %q", got.CoverURL)
	}
}

func TestFetchEpisodesFillsMissingTitles(t *testing.T) {
	srv := newAniVaultFixture(t)
	c := newFixtureClient(t, srv)
	ctx := context.Background()

	series := provider.SearchResult{
		ID:        "26178",
		Provider:  "anivault",
		Title:     "Frieren: Beyond Journey's End",
		MediaType: provider.MediaTypeAnime,
	}
	episodes, err := c.FetchEpisodes(ctx, series)
	if err != nil {
		t.Fatalf("FetchEpisodes: %v", err)
	}
	if len(episodes) != 110 {
		t.Fatalf("got %d episodes, want 110 (55 x sub/dub)", len(episodes))
	}
	first := episodes[0]
	if first.Title != "The Journey's End" || first.Audio != provider.AudioSub ||
		first.Episode != 1 || first.Season != 1 ||
		first.ID != "watch/anivault/26178/sub/1" {
		t.Errorf("first episode = %+v", first)
	}
	if episodes[1].Audio != provider.AudioDub || episodes[1].ID != "watch/anivault/26178/dub/1" {
		t.Errorf("dub row = %+v", episodes[1])
	}
	if episodes[2].Title != "It Didn't Have to Be Magic..." || !episodes[2].Filler {
		t.Errorf("episode 2 = %+v", episodes[2])
	}
	if episodes[4].Episode != 3 || episodes[4].Title != "Episode 3" {
		t.Errorf("filled episode 3 = %+v", episodes[4])
	}
	last := episodes[len(episodes)-1]
	if last.Episode != 55 || last.ID != "watch/anivault/26178/dub/55" {
		t.Errorf("last episode = %+v", last)
	}

	titles, err := c.FetchEpisodeTitles(ctx, series)
	if err != nil {
		t.Fatalf("FetchEpisodeTitles: %v", err)
	}
	if titles[1] != "The Journey's End" || titles[55] != "Episode 55" {
		t.Errorf("titles = %v", titles)
	}

	movie := provider.SearchResult{
		ID:        "555102",
		Provider:  "anivault",
		Title:     "One Piece: The Movie",
		MediaType: provider.MediaTypeMovie,
	}
	movieEpisodes, err := c.FetchEpisodes(ctx, movie)
	if err != nil {
		t.Fatalf("movie FetchEpisodes: %v", err)
	}
	if len(movieEpisodes) != 2 || movieEpisodes[0].Episode != 1 ||
		movieEpisodes[0].Title != "Episode 1" ||
		movieEpisodes[0].ID != "watch/anivault/555102/sub/1" {
		t.Errorf("movie episodes = %+v", movieEpisodes)
	}
}

func TestResolveSourceUnwrapsLanes(t *testing.T) {
	srv := newAniVaultFixture(t)
	c := newFixtureClient(t, srv)
	ctx := context.Background()

	sources, err := c.ResolveSource(ctx, "26178", provider.Episode{
		ID:      "watch/anivault/26178/sub/1",
		Episode: 1,
		Audio:   provider.AudioSub,
	})
	if err != nil {
		t.Fatalf("ResolveSource: %v", err)
	}
	if len(sources) != 5 {
		t.Fatalf("got %d sources, want 5: %+v", len(sources), sources)
	}
	seen := make(map[string]struct{}, len(sources))
	for _, source := range sources {
		if !provider.IsDirectURL(source.URL) {
			t.Errorf("source URL is not direct: %q", source.URL)
		}
		if strings.Contains(source.URL, "/proxy/") {
			t.Errorf("source URL still proxied: %q", source.URL)
		}
		if source.Audio.Track != provider.TrackSub {
			t.Errorf("source %q track = %q, want sub", source.Backend, source.Audio.Track)
		}
		if source.UserAgent != config.DesktopUserAgent {
			t.Errorf("source %q user agent = %q", source.Backend, source.UserAgent)
		}
		if _, dup := seen[source.URL]; dup {
			t.Errorf("duplicate source URL %q", source.URL)
		}
		seen[source.URL] = struct{}{}
	}

	mega := sourceByBackend(t, sources, "MegaPlay Direct")
	if mega.URL != "https://fetch1.nexabloom.top/anime/x/master.m3u8" ||
		mega.Referer != "https://megaplay.buzz/" ||
		mega.Type != provider.SourceTypeHLS ||
		mega.Quality != "Auto" {
		t.Errorf("mega source = %+v", mega)
	}
	if mega.SubType != provider.SubTypeSoft || len(mega.Subtitles) != 1 {
		t.Fatalf("mega subtitles = %+v, subType = %q", mega.Subtitles, mega.SubType)
	}
	if mega.Subtitles[0].URL != "https://mjmff.mysubsplay.com/anime/x/subtitles/eng-2.vtt" ||
		mega.Subtitles[0].Language != "en" ||
		mega.Subtitles[0].Referer != "https://megaplay.buzz/" ||
		!mega.Subtitles[0].Default {
		t.Errorf("mega subtitle = %+v", mega.Subtitles[0])
	}
	if mega.SkipTimes == nil || mega.SkipTimes.OpStart != 0 || mega.SkipTimes.OpEnd != 89 ||
		mega.SkipTimes.EdStart != 1460 || mega.SkipTimes.EdEnd != 1549 {
		t.Errorf("mega skip times = %+v", mega.SkipTimes)
	}

	zoko := sourceByBackend(t, sources, "ZokoAnime")
	if zoko.URL != "https://hls.dramahot.top/p/x/master.m3u8?v=c5" ||
		zoko.Referer != "https://zokoanime.video/stream/mal/52991/1/sub" {
		t.Errorf("zoko source = %+v", zoko)
	}
	if len(zoko.Subtitles) != 1 || zoko.Subtitles[0].Language != "en" ||
		zoko.Subtitles[0].URL != "https://hls.dramahot.top/v/x/subs/en.vtt" {
		t.Errorf("zoko subtitles = %+v", zoko.Subtitles)
	}

	hydrax := sourceByBackend(t, sources, "Hydrax")
	if hydrax.URL != "https://n9netailz.babastream.top/tqkKBChRA.mp4" ||
		hydrax.Type != provider.SourceTypeMP4 ||
		hydrax.Referer != "" ||
		len(hydrax.Subtitles) != 0 {
		t.Errorf("hydrax source = %+v", hydrax)
	}

	reanime := sourceByBackend(t, sources, "HD-2")
	if reanime.URL != "https://fetch8.flixcloud.cc/_v8/x/master.m3u8" ||
		reanime.Referer != "https://flixcloud.cc/" {
		t.Errorf("reanime source = %+v", reanime)
	}
	if len(reanime.Subtitles) != 1 || reanime.Subtitles[0].Language != "en" ||
		reanime.Subtitles[0].URL != "https://fernbucket.cc/subtitles/x/x_eng_3.ass" {
		t.Errorf("reanime subtitles = %+v", reanime.Subtitles)
	}
	if reanime.SkipTimes == nil || reanime.SkipTimes.OpEnd != 90 {
		t.Errorf("reanime skip times = %+v", reanime.SkipTimes)
	}

	heaven := sourceByBackend(t, sources, "AnimeHeaven")
	if heaven.URL != "https://cx.animeheaven.me/video.mp4?token=abc&sig=def" ||
		heaven.Referer != "https://animeheaven.me/anime.php?ak2gr" ||
		heaven.Type != provider.SourceTypeMP4 {
		t.Errorf("animeheaven source = %+v", heaven)
	}
}

func TestResolveSourceDubTrackAndUnavailable(t *testing.T) {
	srv := newAniVaultFixture(t)
	c := newFixtureClient(t, srv)
	ctx := context.Background()

	dubSources, err := c.ResolveSource(ctx, "26178", provider.Episode{
		ID:      "watch/anivault/26178/dub/1",
		Episode: 1,
		Audio:   provider.AudioDub,
	})
	if err != nil {
		t.Fatalf("ResolveSource dub: %v", err)
	}
	if len(dubSources) == 0 {
		t.Fatal("no dub sources")
	}
	for _, source := range dubSources {
		if source.Audio.Track != provider.TrackDub {
			t.Errorf("dub source %q track = %q", source.Backend, source.Audio.Track)
		}
	}

	_, err = c.ResolveSource(ctx, "999", provider.Episode{
		ID:      "watch/anivault/999/dub/1",
		Episode: 1,
		Audio:   provider.AudioDub,
	})
	if !errors.Is(err, provider.ErrAudioUnavailable) {
		t.Fatalf("dub unavailable error = %v, want ErrAudioUnavailable", err)
	}

	_, err = c.ResolveSource(ctx, "998", provider.Episode{
		ID:      "watch/anivault/998/dub/1",
		Episode: 1,
		Audio:   provider.AudioDub,
	})
	if err == nil || errors.Is(err, provider.ErrAudioUnavailable) {
		t.Fatalf("mixed lane failure error = %v, want non-unavailable error", err)
	}
}

func TestResolveSourceMapsForeignAniListID(t *testing.T) {
	srv := newAniVaultFixture(t)
	c := newFixtureClient(t, srv)
	ctx := context.Background()

	sources, err := c.ResolveSource(ctx, "154587", provider.Episode{
		ID:      "watch/miruro/999/sub/1",
		Episode: 1,
		Audio:   provider.AudioSub,
	})
	if err != nil {
		t.Fatalf("ResolveSource foreign: %v", err)
	}
	sourceByBackend(t, sources, "MegaPlay Direct")

	episodes, err := c.FetchEpisodes(ctx, provider.SearchResult{
		ID:        "154587",
		Provider:  "miruro",
		Title:     "Frieren: Beyond Journey's End",
		AniListID: 154587,
		MediaType: provider.MediaTypeAnime,
	})
	if err != nil {
		t.Fatalf("FetchEpisodes foreign: %v", err)
	}
	if len(episodes) != 110 {
		t.Fatalf("foreign episodes = %d, want 110", len(episodes))
	}
}
