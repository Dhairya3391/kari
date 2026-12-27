package animetsu

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"kari/internal/config"
	"kari/internal/provider"
)

func testClient(t *testing.T, mux *http.ServeMux) *Client {
	t.Helper()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c, err := NewClientWithBase(srv.URL)
	if err != nil {
		t.Fatalf("NewClientWithBase: %v", err)
	}
	return c
}

func writeJSON(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if _, err := fmt.Fprint(w, body); err != nil {
		t.Errorf("write response: %v", err)
	}
}

func proxyURL(raw string) string {
	return "https://api.animetsu.site/proxy?url=" + url.QueryEscape(raw) + "&ref=https%3A%2F%2Fstrm.cx%2F&vtt=1"
}

func TestSearchMapsAniListCatalog(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v2/api/anime/search", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("query") != "frieren" {
			t.Errorf("query = %q", r.URL.Query().Get("query"))
		}
		if got := r.Header.Get("Referer"); got != config.AnimetsuReferer {
			t.Errorf("Referer = %q", got)
		}
		if got := r.Header.Get("Origin"); got != "https://animetsu.me" {
			t.Errorf("Origin = %q", got)
		}
		writeJSON(t, w, `{"results":[
			{"anilist_id":154587,"mal_id":52991,"title":{"english":"Frieren: Beyond Journey's End","romaji":"Sousou no Frieren","native":"葬送のフリーレン"},"format":"TV","year":2023,"genres":["Adventure","Drama"],"description":" A mage's journey. ","cover_image":{"extraLarge":"https://img.example/xl.jpg","large":"https://img.example/l.jpg"}},
			{"anilist_id":21519,"mal_id":21519,"title":{"english":"","romaji":"Kimi no Na wa","native":"君の名は。"},"format":"MOVIE","year":0,"seasonYear":2016,"description":"","cover_image":{"large":"https://img.example/movie.jpg"}},
			{"anilist_id":0,"title":{"english":"Broken"}}
		]}`)
	})
	c := testClient(t, mux)

	got, err := c.Search(context.Background(), "frieren", provider.ModeAnime)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len(results) = %d, want 2", len(got))
	}
	first := got[0]
	if first.ID != "154587" || first.AniListID != 154587 || first.MALID != 52991 {
		t.Errorf("ids = %q/%d/%d", first.ID, first.AniListID, first.MALID)
	}
	if first.Title != "Frieren: Beyond Journey's End" {
		t.Errorf("Title = %q", first.Title)
	}
	if first.Type != provider.ModeAnime || first.MediaType != provider.MediaTypeAnime {
		t.Errorf("type = %q/%q", first.Type, first.MediaType)
	}
	if first.Year != "2023" || first.CoverURL != "https://img.example/xl.jpg" {
		t.Errorf("year/cover = %q/%q", first.Year, first.CoverURL)
	}
	if first.Overview != "A mage's journey." || len(first.Genres) != 2 {
		t.Errorf("overview/genres = %q/%v", first.Overview, first.Genres)
	}
	movie := got[1]
	if movie.Title != "Kimi no Na wa" || movie.MediaType != provider.MediaTypeMovie {
		t.Errorf("movie title/type = %q/%q", movie.Title, movie.MediaType)
	}
	if movie.Year != "2016" || movie.CoverURL != "https://img.example/movie.jpg" {
		t.Errorf("movie year/cover = %q/%q", movie.Year, movie.CoverURL)
	}
}

func TestSearchReturnsNoResultsForEmptyCatalog(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v2/api/anime/search", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, `{"results":[]}`)
	})
	c := testClient(t, mux)

	_, err := c.Search(context.Background(), "missing", provider.ModeAnime)
	if !errors.Is(err, provider.ErrNoResults) {
		t.Fatalf("Search error = %v, want ErrNoResults", err)
	}
}

func TestFetchEpisodesExpandsAudioTracks(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v2/api/anime/eps/154587", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("compact") != "1" || r.URL.Query().Get("rev") != "80" {
			t.Errorf("query = %q", r.URL.RawQuery)
		}
		writeJSON(t, w, `[
			{"ep_num":1,"name":"The Journey's End","is_filler":false,"sub":true,"dub":true},
			{"ep_num":2,"name":"","is_filler":true,"sub":true,"dub":false},
			{"ep_num":3,"name":"Neither","is_filler":false,"sub":false,"dub":false},
			{"ep_num":0,"name":"Invalid","sub":true,"dub":true}
		]`)
	})
	c := testClient(t, mux)

	got, err := c.FetchEpisodes(context.Background(), provider.SearchResult{
		Title: "Frieren", ID: "999", AniListID: 154587,
	})
	if err != nil {
		t.Fatalf("FetchEpisodes: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("len(episodes) = %d, want 4", len(got))
	}
	want := []provider.Episode{
		{Title: "The Journey's End", ID: "watch/animetsu/154587/sub/1", Episode: 1, Season: 1, Audio: provider.AudioSub},
		{Title: "The Journey's End", ID: "watch/animetsu/154587/dub/1", Episode: 1, Season: 1, Audio: provider.AudioDub},
		{Title: "Episode 2", ID: "watch/animetsu/154587/sub/2", Episode: 2, Season: 1, Audio: provider.AudioSub, Filler: true},
		{Title: "Neither", ID: "watch/animetsu/154587/sub/3", Episode: 3, Season: 1, Audio: provider.AudioSub},
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("episode[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestResolveSourceUnwrapsStreamsAndSubtitles(t *testing.T) {
	sunSource := proxyURL("https://garden.example/master.m3u8")
	englishSub := proxyURL("https://subs.example/english.ass")
	germanSub := proxyURL("https://subs.example/german.ass")
	gg720 := proxyURL("https://www.animegg.org/play/1/video.mp4")
	gg1080 := proxyURL("https://www.animegg.org/play/2/video.mp4")

	mux := http.NewServeMux()
	mux.HandleFunc("/v2/api/anime/servers/154587/1", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, `[
			{"id":"sun","name":"sun","tip":"Soft Sub, Multi Quality, Fast","default":true},
			{"id":"animegg","name":"gg","tip":"Hard Sub, Multi Quality","default":false},
			{"id":"cloud","name":"cloud","tip":"Embed Player, Soft Sub, DL","default":false}
		]`)
	})
	mux.HandleFunc("/v2/api/anime/oppai/154587/1", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("source_type") != provider.AudioSub {
			t.Errorf("source_type = %q", r.URL.Query().Get("source_type"))
		}
		switch r.URL.Query().Get("server") {
		case "sun":
			writeJSON(t, w, fmt.Sprintf(`{
				"headers":{"Referer":"https://strm.cx/"},
				"sources":[{"url":%q,"quality":"auto","type":"video/mpegurl"}],
				"subtitles":[
					{"url":%q,"label":"English (Full / Default / ASS)","lang":"en","default":true},
					{"url":%q,"label":"German (Full)","lang":"ge","default":false},
					{"url":%q,"label":"English duplicate","lang":"en","default":false}
				],
				"skips":{
					"intro":{"start":0,"end":90,"title":"Opening"},
					"outro":{"start":1459,"end":1549,"title":"Ending"}
				}
			}`, sunSource, englishSub, germanSub, englishSub))
		case "animegg":
			writeJSON(t, w, fmt.Sprintf(`{
				"headers":{"Referer":"https://www.animegg.org/"},
				"sources":[
					{"url":%q,"quality":"720p","type":"video/mp4"},
					{"url":%q,"quality":"1080p","type":"video/mp4"}
				],
				"subtitles":[]
			}`, gg720, gg1080))
		case "cloud":
			writeJSON(t, w, `{
				"headers":{"Referer":"https://flixcloud.cc/"},
				"sources":[{"url":"https://flixcloud.cc/e/abc?v=1","quality":"1080p","type":"iframe"}],
				"subtitles":[]
			}`)
		default:
			t.Errorf("unexpected server %q", r.URL.Query().Get("server"))
			http.NotFound(w, r)
		}
	})
	c := testClient(t, mux)

	got, err := c.ResolveSource(context.Background(), "154587", provider.Episode{
		ID: "watch/animetsu/154587/sub/1", Episode: 1, Audio: provider.AudioSub,
	})
	if err != nil {
		t.Fatalf("ResolveSource: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("len(sources) = %d, want 3: %+v", len(got), got)
	}

	byBackend := map[string][]provider.MediaSource{}
	for _, src := range got {
		byBackend[src.Backend] = append(byBackend[src.Backend], src)
	}
	if len(byBackend["sun"]) != 1 {
		t.Fatalf("sun sources = %d, want 1", len(byBackend["sun"]))
	}
	sun := byBackend["sun"][0]
	if sun.URL != "https://garden.example/master.m3u8" {
		t.Errorf("sun URL = %q", sun.URL)
	}
	if sun.Quality != "Auto" || sun.Type != provider.SourceTypeHLS {
		t.Errorf("sun quality/type = %q/%q", sun.Quality, sun.Type)
	}
	if sun.Referer != "https://strm.cx/" || sun.Audio.Track != provider.TrackSub {
		t.Errorf("sun referer/track = %q/%q", sun.Referer, sun.Audio.Track)
	}
	if sun.SubType != provider.SubTypeSoft {
		t.Errorf("sun SubType = %q, want soft", sun.SubType)
	}
	if len(sun.Subtitles) != 2 {
		t.Fatalf("sun subtitles = %d, want 2", len(sun.Subtitles))
	}
	if sub := sun.Subtitles[0]; sub.URL != "https://subs.example/english.ass" || sub.Language != "en" || !sub.Default || sub.Referer != "https://strm.cx/" {
		t.Errorf("subtitle[0] = %+v", sub)
	}
	if sub := sun.Subtitles[1]; sub.URL != "https://subs.example/german.ass" || sub.Language != "de" || sub.Default {
		t.Errorf("subtitle[1] = %+v", sub)
	}
	if sun.SkipTimes == nil || sun.SkipTimes.OpStart != 0 || sun.SkipTimes.OpEnd != 90 ||
		sun.SkipTimes.EdStart != 1459 || sun.SkipTimes.EdEnd != 1549 || sun.SkipTimes.Source != providerID {
		t.Errorf("sun SkipTimes = %+v", sun.SkipTimes)
	}

	if len(byBackend["animegg"]) != 2 {
		t.Fatalf("animegg sources = %d, want 2", len(byBackend["animegg"]))
	}
	gg := byBackend["animegg"][0]
	if gg.URL != "https://www.animegg.org/play/1/video.mp4" || gg.Type != provider.SourceTypeMP4 {
		t.Errorf("animegg URL/type = %q/%q", gg.URL, gg.Type)
	}
	if gg.Quality != "720p" || gg.SubType != provider.SubTypeHard || gg.Referer != "https://www.animegg.org/" {
		t.Errorf("animegg quality/subtype/referer = %q/%q/%q", gg.Quality, gg.SubType, gg.Referer)
	}
	if byBackend["cloud"] != nil {
		t.Errorf("cloud iframe source should be dropped: %+v", byBackend["cloud"])
	}
}

func TestResolveSourceDubAndFallbacks(t *testing.T) {
	t.Run("dub track", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/v2/api/anime/servers/154587/1", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(t, w, `[{"id":"sun","tip":"Soft Sub","default":true}]`)
		})
		mux.HandleFunc("/v2/api/anime/oppai/154587/1", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("source_type") != provider.AudioDub {
				t.Errorf("source_type = %q", r.URL.Query().Get("source_type"))
			}
			writeJSON(t, w, fmt.Sprintf(`{
				"headers":{"Referer":"https://strm.cx/"},
				"sources":[{"url":%q,"quality":"auto","type":"video/mpegurl"}],
				"subtitles":[],
				"intro":{"start":5,"end":60,"title":"Intro"}
			}`, proxyURL("https://garden.example/dub.m3u8")))
		})
		c := testClient(t, mux)

		got, err := c.ResolveSource(context.Background(), "154587", provider.Episode{
			ID: "watch/animetsu/154587/dub/1", Episode: 1, Audio: provider.AudioDub,
		})
		if err != nil {
			t.Fatalf("ResolveSource: %v", err)
		}
		if len(got) != 1 || got[0].Audio.Track != provider.TrackDub {
			t.Fatalf("sources = %+v, want one dub track", got)
		}
		if got[0].SkipTimes == nil || got[0].SkipTimes.OpStart != 5 || got[0].SkipTimes.OpEnd != 60 {
			t.Errorf("SkipTimes = %+v", got[0].SkipTimes)
		}
	})

	t.Run("dub unavailable", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/v2/api/anime/servers/154587/1", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(t, w, `[{"id":"sun","tip":"Soft Sub","default":true}]`)
		})
		mux.HandleFunc("/v2/api/anime/oppai/154587/1", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(t, w, `{"headers":{},"sources":[],"subtitles":[],"error":"No dub source found"}`)
		})
		c := testClient(t, mux)

		_, err := c.ResolveSource(context.Background(), "154587", provider.Episode{
			ID: "watch/animetsu/154587/dub/1", Episode: 1, Audio: provider.AudioDub,
		})
		if !errors.Is(err, provider.ErrAudioUnavailable) {
			t.Fatalf("ResolveSource error = %v, want ErrAudioUnavailable", err)
		}
	})

	t.Run("server listing fails falls back to default", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/v2/api/anime/servers/154587/1", func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		})
		mux.HandleFunc("/v2/api/anime/oppai/154587/1", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("server") != "default" {
				t.Errorf("server = %q, want default", r.URL.Query().Get("server"))
			}
			writeJSON(t, w, fmt.Sprintf(`{
				"headers":{"Referer":"https://strm.cx/"},
				"sources":[{"url":%q,"quality":"auto","type":"video/mpegurl"}],
				"subtitles":[]
			}`, proxyURL("https://garden.example/master.m3u8")))
		})
		c := testClient(t, mux)

		got, err := c.ResolveSource(context.Background(), "154587", provider.Episode{
			ID: "watch/animetsu/154587/sub/1", Episode: 1, Audio: provider.AudioSub,
		})
		if err != nil {
			t.Fatalf("ResolveSource: %v", err)
		}
		if len(got) != 1 || got[0].URL != "https://garden.example/master.m3u8" {
			t.Fatalf("sources = %+v", got)
		}
	})
}
