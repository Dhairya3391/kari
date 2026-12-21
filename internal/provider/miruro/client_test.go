package miruro

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"kari/internal/provider"
)

// searchFixture is a search __data.json payload with two catalog entries:
// Naruto (AniList 20) and a record without any AniList mapping.
const searchFixture = `{"type":"data","nodes":[{"type":"data","data":[0]},{"type":"data","data":[{"mode":1,"items":2},"anime",[3,13],{"id":4,"external_ids":5,"title":7,"format":10,"season_year":11,"cover_url":12},"SHOWID",{"anilist":6},["20"],{"english":8,"romaji":9},"Naruto","NARUTO","TV",2002,"https://cover.example.com/naruto.jpg",{"id":14,"external_ids":15,"title":16,"format":10,"season_year":17,"cover_url":18},"OTHER",{"mal":["1"]},"No Game",2014,"https://cover.example.com/nogame.jpg"]}]}`

// episodesChunk is the streamed episode-list chunk of a watch payload.
const episodesChunk = `{"type":"chunk","id":1,"data":[{"episodes":1,"currentEpisode":2},[3],1,{"id":4,"number":5,"title":6,"filler":7},"ep1",1,"Enter",false]}`

// tracksChunk is the streamed source chunk: one ssub pool (bee) with a
// signed HLS master, external subtitles, and the upstream ranking.
const tracksChunk = `{"type":"chunk","id":2,"data":[{"episodeNumber":1,"tracks":1,"providerOrder":2},[3],["bee"],{"track":4,"providers":5},"ssub",[6],{"provider":7,"servers":8,"subtitles":19},"bee",[9],{"server":10,"headers":11,"streams":13,"embed":18},"Vidstream-1",{"Referer":12},"https://megaplay.buzz/",[14],{"url":15,"format":16,"quality":17},"https://cdn.example.com/master.m3u8?token=abc","hls","",null,[20],{"language":21,"label":22,"file":23,"default":24},"en","English","https://cdn.example.com/en.vtt",true]}`

// newFixture serves canned __data.json payloads: search matches, a slug
// redirect for the placeholder slug, and the multi-line watch payload for
// the canonical slug.
func newFixture(t *testing.T) *Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/search/__data.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, searchFixture)
	})
	mux.HandleFunc("/watch/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/x") {
			// The plain watch page redirects the placeholder slug over HTTP.
			w.Header().Set("Location", "/watch/SHOWID/naruto?ep=1")
			w.WriteHeader(http.StatusMovedPermanently)
			return
		}
		if strings.Contains(r.URL.Path, "/x/") {
			fmt.Fprint(w, `{"type":"redirect","location":"/watch/SHOWID/naruto?ep=1"}`)
			return
		}
		fmt.Fprint(w, `{"type":"data","nodes":[{"type":"data","data":[0]}]}`+"\n"+episodesChunk+"\n"+tracksChunk+"\n")
	})
	mux.HandleFunc("/graphql", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":{"Media":{"id":20,"title":{"romaji":"NARUTO","english":"Naruto","userPreferred":"Naruto","native":"NARUTO"},"synonyms":[],"seasonYear":2002,"format":"TV"}}}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c, err := NewClientWithBases(srv.URL, srv.URL+"/graphql")
	if err != nil {
		t.Fatalf("NewClientWithBases: %v", err)
	}
	return c
}

// TestMiruroReusesFetchedRoster keeps the service's title lookup from
// downloading the same watch payload a second time.
func TestMiruroReusesFetchedRoster(t *testing.T) {
	var canonicalWatchRequests atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/search/__data.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, searchFixture)
	})
	mux.HandleFunc("/watch/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/x") {
			// The slug probe carries no payload; a 301 names the canonical slug.
			w.Header().Set("Location", "/watch/SHOWID/naruto?ep=1")
			w.WriteHeader(http.StatusMovedPermanently)
			return
		}
		if strings.Contains(r.URL.Path, "/x/") {
			fmt.Fprint(w, `{"type":"redirect","location":"/watch/SHOWID/naruto?ep=1"}`)
			return
		}
		canonicalWatchRequests.Add(1)
		fmt.Fprint(w, `{"type":"data","nodes":[{"type":"data","data":[0]}]}`+"\n"+episodesChunk+"\n"+tracksChunk+"\n")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c, err := NewClientWithBases(srv.URL, srv.URL+"/graphql")
	if err != nil {
		t.Fatalf("NewClientWithBases: %v", err)
	}
	ctx := context.Background()
	series := provider.SearchResult{ID: "20", Title: "Naruto"}
	if _, err := c.FetchEpisodes(ctx, series); err != nil {
		t.Fatalf("FetchEpisodes: %v", err)
	}
	if _, err := c.FetchEpisodeTitles(ctx, series); err != nil {
		t.Fatalf("FetchEpisodeTitles: %v", err)
	}
	if got := canonicalWatchRequests.Load(); got != 1 {
		t.Fatalf("canonical watch requests = %d, want 1 (slug probe + one payload)", got)
	}
}

func TestMiruroCapabilities(t *testing.T) {
	c, err := NewClient()
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if c.Name() != "miruro" || c.Alias() == "" {
		t.Errorf("identity wrong: %q %q", c.Name(), c.Alias())
	}
	if len(c.Modes()) != 1 || c.Modes()[0].Name != provider.ModeAnime {
		t.Errorf("modes = %+v, want anime only", c.Modes())
	}
	if !c.RequiresEpisodeListForMovies() {
		t.Error("movies must go through the episode flow")
	}
	if !c.Features(provider.ModeAnime).AudioSelection {
		t.Error("anime must declare audio selection")
	}
	if got := c.Features(provider.ModeMovies); got.AudioSelection {
		t.Error("non-anime modes must not declare audio selection")
	}
}

func TestMiruroFetchEpisodeTitles(t *testing.T) {
	c := newFixture(t)
	titles, err := c.FetchEpisodeTitles(context.Background(), provider.SearchResult{ID: "20", Title: "Naruto"})
	if err != nil {
		t.Fatalf("FetchEpisodeTitles: %v", err)
	}
	if titles[1] != "Enter" {
		t.Fatalf("titles = %#v, want the watch payload's own title", titles)
	}
}

func TestMiruroSearchKeepsAniListIDs(t *testing.T) {
	c := newFixture(t)
	results, err := c.Search(context.Background(), "naruto", provider.ModeAnime)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("results = %d, want 1 (unmapped entry skipped)", len(results))
	}
	got := results[0]
	if got.ID != "20" {
		t.Errorf("ID = %q, want AniList id 20", got.ID)
	}
	if got.Title != "Naruto" {
		t.Errorf("Title = %q, want Naruto", got.Title)
	}
	if got.Year != "2002" {
		t.Errorf("Year = %q, want 2002", got.Year)
	}
	if got.MediaType != provider.MediaTypeAnime {
		t.Errorf("MediaType = %q, want anime", got.MediaType)
	}
	if got.AniListID != 20 {
		t.Errorf("AniListID = %d, want 20", got.AniListID)
	}
	if got.CoverURL == "" {
		t.Error("CoverURL must be stamped from the catalog")
	}
}

func TestMiruroMovieUsesTMDBMovieID(t *testing.T) {
	const fixture = `{"type":"data","nodes":[{"type":"data","data":[0]},{"type":"data","data":[{"items":1},[2],{"id":3,"external_ids":4,"title":7,"format":11,"cover_url":12},"SHOW",{"anilist":5,"tmdb_movie":6,"tmdb_tv":8},["17"],["55"],{"english":9,"romaji":10},["99"],"Your Name","Your Name","MOVIE","https://cover.example.com/x.jpg"]}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, fixture)
	}))
	defer srv.Close()
	c, err := NewClientWithBases(srv.URL, srv.URL+"/graphql")
	if err != nil {
		t.Fatalf("NewClientWithBases: %v", err)
	}
	results, err := c.Search(context.Background(), "your name", provider.ModeAnime)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("results = %d, want 1", len(results))
	}
	if results[0].MediaType != provider.MediaTypeMovie || results[0].TMDBID != 55 {
		t.Fatalf("result = %+v, want movie with tmdb_movie id 55", results[0])
	}
}

func TestMiruroSearchEmptyQuery(t *testing.T) {
	c := newFixture(t)
	if _, err := c.Search(context.Background(), "  ", provider.ModeAnime); err == nil {
		t.Error("empty query must fail")
	}
}

func TestMiruroFetchEpisodes(t *testing.T) {
	c := newFixture(t)
	eps, err := c.FetchEpisodes(context.Background(), provider.SearchResult{ID: "20", Title: "Naruto"})
	if err != nil {
		t.Fatalf("FetchEpisodes: %v", err)
	}
	if len(eps) != 2 {
		t.Fatalf("episodes = %d, want sub+dub pair", len(eps))
	}
	if eps[0].Audio != provider.AudioSub || eps[1].Audio != provider.AudioDub {
		t.Errorf("audios = %q %q, want sub dub", eps[0].Audio, eps[1].Audio)
	}
	for _, ep := range eps {
		if ep.Episode != 1 || ep.Season != 1 {
			t.Errorf("episode = S%dE%d, want S1E1", ep.Season, ep.Episode)
		}
		if !strings.HasPrefix(ep.ID, "watch/miruro/SHOWID/") {
			t.Errorf("episode ID = %q, want miruro handle", ep.ID)
		}
	}
	if eps[0].Title != "Enter" {
		t.Errorf("title = %q, want Enter", eps[0].Title)
	}
}

// A catalog that reports only the raw count must still emit both tracks
// instead of an empty roster.
func TestMiruroPartialEpisodeCounts(t *testing.T) {
	search := strings.Replace(searchFixture, `"cover_url":12}`, `"cover_url":12,"episode_counts":19}`, 1)
	search = strings.Replace(search, `"https://cover.example.com/nogame.jpg"]`, `"https://cover.example.com/nogame.jpg",{"raw":1}]`, 1)
	if !strings.Contains(search, `"episode_counts":19`) || !strings.Contains(search, `{"raw":1}`) {
		t.Fatal("fixture rewrite failed")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/search/__data.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, search)
	})
	mux.HandleFunc("/watch/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/x") {
			w.Header().Set("Location", "/watch/SHOWID/naruto?ep=1")
			w.WriteHeader(http.StatusMovedPermanently)
			return
		}
		if strings.Contains(r.URL.Path, "/x/") {
			fmt.Fprint(w, `{"type":"redirect","location":"/watch/SHOWID/naruto?ep=1"}`)
			return
		}
		fmt.Fprint(w, `{"type":"data","nodes":[{"type":"data","data":[0]}]}`+"\n"+episodesChunk+"\n"+tracksChunk+"\n")
	})
	mux.HandleFunc("/graphql", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":{"Media":{"id":20,"title":{"romaji":"NARUTO","english":"Naruto","userPreferred":"Naruto","native":"NARUTO"},"synonyms":[],"seasonYear":2002,"format":"TV"}}}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c, err := NewClientWithBases(srv.URL, srv.URL+"/graphql")
	if err != nil {
		t.Fatalf("NewClientWithBases: %v", err)
	}

	eps, err := c.FetchEpisodes(context.Background(), provider.SearchResult{ID: "20", Title: "Naruto"})
	if err != nil {
		t.Fatalf("FetchEpisodes: %v", err)
	}
	if len(eps) != 2 || eps[0].Audio != provider.AudioSub || eps[1].Audio != provider.AudioDub {
		t.Fatalf("episodes = %+v, want the sub+dub fallback pair", eps)
	}
}

func TestMiruroResolveSub(t *testing.T) {
	c := newFixture(t)
	sources, err := c.ResolveSource(context.Background(), "20", provider.Episode{
		ID:      "watch/miruro/SHOWID/sub/1",
		Episode: 1,
		Audio:   provider.AudioSub,
	})
	if err != nil {
		t.Fatalf("ResolveSource: %v", err)
	}
	if len(sources) != 1 {
		t.Fatalf("sources = %d, want 1", len(sources))
	}
	s := sources[0]
	if s.URL != "https://cdn.example.com/master.m3u8?token=abc" {
		t.Errorf("URL = %q", s.URL)
	}
	if s.Quality != "Auto" || s.Backend != "Vidstream-1" {
		t.Errorf("quality/backend = %q/%q, want Auto/Vidstream-1", s.Quality, s.Backend)
	}
	if s.Referer != "https://megaplay.buzz/" {
		t.Errorf("Referer = %q", s.Referer)
	}
	if s.Type != provider.SourceTypeHLS {
		t.Errorf("Type = %q, want hls", s.Type)
	}
	if s.SubType != provider.SubTypeSoft {
		t.Errorf("SubType = %q, want soft", s.SubType)
	}
	if len(s.ExtraArgs) != 0 {
		t.Errorf("extensioned playlists need no demuxer quirk, got %v", s.ExtraArgs)
	}
	if len(s.Subtitles) != 1 || s.Subtitles[0].URL != "https://cdn.example.com/en.vtt" {
		t.Errorf("Subtitles = %+v, want the english vtt", s.Subtitles)
	} else if s.Subtitles[0].Referer != "https://megaplay.buzz/" {
		t.Errorf("subtitle Referer = %q, want server Referer", s.Subtitles[0].Referer)
	}
	if s.Height != 0 {
		t.Errorf("Height = %d, want 0 (upstream resolution is null)", s.Height)
	}
}

// TestSubtitleFormatWinsOverExtension proves an upstream-declared caption
// format is honoured even when the CDN hides the real extension.
func TestSubtitleFormatWinsOverExtension(t *testing.T) {
	pe := providerEntry{
		name:  "bee",
		track: "ssub",
		servers: []serverEntry{{
			server:  "Vidstream-1",
			referer: "https://megaplay.buzz/",
			streams: []streamEntry{{url: "https://cdn.example.com/master.m3u8", format: "hls"}},
		}},
		subtitles: []subtitleEntry{
			{file: "https://cdn.example.com/opaque?id=1", format: "vtt", language: "en"},
			{file: "https://cdn.example.com/video.m3u8", format: "vtt", language: "ja"},
			{file: "https://cdn.example.com/track.vtt", format: "mp4", language: "fr"},
		},
	}
	got := serverSources(pe)
	if len(got) != 1 || len(got[0].Subtitles) != 2 {
		t.Fatalf("sources/subtitles = %d/%v, want 1/2 kept by format", len(got), got)
	}
	if got[0].Subtitles[0].Language != "en" || got[0].Subtitles[1].Language != "ja" {
		t.Errorf("subtitle languages = %+v, want en and ja", got[0].Subtitles)
	}
}

// TestServerSourcesResolveSubtitleLanguageFromLabel covers upstream's
// nonstandard codes ("in", "ge", "fi" for Filipino): the label is the source
// of truth when it names a curated language.
func TestServerSourcesResolveSubtitleLanguageFromLabel(t *testing.T) {
	pe := providerEntry{
		name:  "sun",
		track: "ssub",
		servers: []serverEntry{{
			server:  "Vid",
			referer: "https://ultracloud.cc/",
			streams: []streamEntry{{url: "https://cdn.example.com/master.m3u8", format: "hls"}},
		}},
		subtitles: []subtitleEntry{
			{file: "https://cdn.example.com/a.vtt", format: "vtt", language: "fi", label: "Filipino (Philippines, Filipino - Filipino)"},
			{file: "https://cdn.example.com/b.vtt", format: "vtt", language: "in", label: "Indonesian (Indonesia, Bahasa Indonesia - Indonesian)"},
			{file: "https://cdn.example.com/c.vtt", format: "vtt", language: "ge", label: "German (Germany, Deutsch - German)"},
		},
	}
	got := serverSources(pe)
	if len(got) != 1 || len(got[0].Subtitles) != 3 {
		t.Fatalf("sources/subtitles = %d/%v, want 1/3", len(got), got)
	}
	want := []string{"fil", "id", "de"}
	for i, tag := range want {
		if got[0].Subtitles[i].Language != tag {
			t.Errorf("subtitle[%d].Language = %q, want %q", i, got[0].Subtitles[i].Language, tag)
		}
	}
}

func TestMiruroResolveDubUnavailable(t *testing.T) {
	c := newFixture(t)
	_, err := c.ResolveSource(context.Background(), "20", provider.Episode{
		ID:      "watch/miruro/SHOWID/dub/1",
		Episode: 1,
		Audio:   provider.AudioDub,
	})
	if !errors.Is(err, provider.ErrAudioUnavailable) {
		t.Fatalf("err = %v, want ErrAudioUnavailable", err)
	}
}

func TestMiruroResolveCrossProviderEpisode(t *testing.T) {
	c := newFixture(t)
	sources, err := c.ResolveSource(context.Background(), "20", provider.Episode{
		Episode: 1,
		Audio:   provider.AudioSub,
	})
	if err != nil {
		t.Fatalf("ResolveSource: %v", err)
	}
	if len(sources) != 1 {
		t.Fatalf("sources = %d, want 1", len(sources))
	}
}

func TestServerSourceSubTypes(t *testing.T) {
	mk := func(track string) providerEntry {
		return providerEntry{
			name:  "bee",
			track: track,
			servers: []serverEntry{{
				server:  "Vidstream-1",
				referer: "https://megaplay.buzz/",
				streams: []streamEntry{{url: "https://cdn.example.com/master.m3u8", format: "hls"}},
			}},
		}
	}
	for _, tc := range []struct {
		track string
		want  string
	}{
		{"ssub", provider.SubTypeSoft},
		{"sub", provider.SubTypeHard},
		{"dub", ""},
	} {
		got := serverSources(mk(tc.track))
		if len(got) != 1 {
			t.Fatalf("track %q: sources = %d, want 1", tc.track, len(got))
		}
		if got[0].SubType != tc.want {
			t.Errorf("track %q: SubType = %q, want %q", tc.track, got[0].SubType, tc.want)
		}
	}
}

func TestDeadHost(t *testing.T) {
	if !deadHost("https://megap.shiora.top/abc/master.m3u8?token=x") {
		t.Error("shiora host must be dropped (serves ad slideshows)")
	}
	if !deadHost("https://x.megap.shiora.top/abc/master.m3u8") {
		t.Error("shiora subdomains must be dropped")
	}
	if deadHost("https://fetch.nexabloom.top/anime/abc/master.m3u8?token=x") {
		t.Error("working hosts must be kept")
	}
	if deadHost("not a url \x7f") {
		t.Error("unparsable URLs must be kept (fail open)")
	}
}

func TestDemuxerQuirk(t *testing.T) { // Extensionless HLS (Vidplay answers image/jpeg) needs forcing.
	if got := demuxerQuirk("https://cdn.example.com/cdn/abc123?t.m3u8", provider.SourceTypeHLS); len(got) != 2 {
		t.Errorf("quirk = %v, want lavf+hls forcing", got)
	}
	if got := demuxerQuirk("https://cdn.example.com/master.m3u8?token=abc", provider.SourceTypeHLS); len(got) != 0 {
		t.Errorf("quirk = %v, want none for extensioned playlists", got)
	}
	if got := demuxerQuirk("https://cdn.example.com/v.mp4", provider.SourceTypeMP4); len(got) != 0 {
		t.Errorf("quirk = %v, want none for mp4", got)
	}
}

func TestStreamType(t *testing.T) {
	if got := streamType(streamEntry{url: "https://cdn.example.com/m.m3u8", format: "hls"}); got != provider.SourceTypeHLS {
		t.Errorf("hls = %q", got)
	}
	if got := streamType(streamEntry{url: "https://cdn.example.com/v", format: "mp4"}); got != provider.SourceTypeMP4 {
		t.Errorf("mp4 = %q", got)
	}
	if got := streamType(streamEntry{url: "https://cdn.example.com/v.mp4"}); got != provider.SourceTypeMP4 {
		t.Errorf("mp4 url = %q", got)
	}
	if got := streamType(streamEntry{url: "https://cdn.example.com/embed"}); got != "" {
		t.Errorf("embed = %q, want dropped", got)
	}
}

func TestRedirectSlug(t *testing.T) {
	slug := redirectSlug([]byte(`{"type":"redirect","location":"/watch/SHOWID/naruto?ep=1"}`))
	if slug != "naruto" {
		t.Errorf("slug = %q, want naruto", slug)
	}
	if slug := redirectSlug([]byte(`{"type":"data","nodes":[]}`)); slug != "" {
		t.Errorf("slug = %q, want empty for data docs", slug)
	}
}

func TestDecodeSkipTimes(t *testing.T) {
	t.Run("skipTimes array", func(t *testing.T) {
		m := map[string]any{
			"skipTimes": []any{
				map[string]any{"kind": "intro", "start": 0.0, "end": 89.5},
				map[string]any{"kind": "outro", "start": 1460.0, "end": 1549.0},
			},
		}
		st := decodeSkipTimes(m)
		if st == nil {
			t.Fatal("expected non-nil SkipTimes")
		}
		if st.OpStart != 0.0 || st.OpEnd != 89.5 {
			t.Errorf("Op times = (%f, %f), want (0, 89.5)", st.OpStart, st.OpEnd)
		}
		if st.EdStart != 1460.0 || st.EdEnd != 1549.0 {
			t.Errorf("Ed times = (%f, %f), want (1460, 1549)", st.EdStart, st.EdEnd)
		}
	})

	t.Run("skip_times array with ints", func(t *testing.T) {
		m := map[string]any{
			"skip_times": []any{
				map[string]any{"kind": "op", "start": 10, "end": 100},
				map[string]any{"kind": "ed", "start": 1300, "end": 1390},
				map[string]any{"kind": "recap", "start": 0, "end": 10},
				map[string]any{"kind": "preview", "start": 1390, "end": 1420},
			},
		}
		st := decodeSkipTimes(m)
		if st == nil {
			t.Fatal("expected non-nil SkipTimes")
		}
		if st.OpStart != 10 || st.OpEnd != 100 {
			t.Errorf("Op = (%f, %f)", st.OpStart, st.OpEnd)
		}
		if st.EdStart != 1300 || st.EdEnd != 1390 {
			t.Errorf("Ed = (%f, %f)", st.EdStart, st.EdEnd)
		}
		if st.RecapStart != 0 || st.RecapEnd != 10 {
			t.Errorf("Recap = (%f, %f)", st.RecapStart, st.RecapEnd)
		}
		if st.PreviewStart != 1390 || st.PreviewEnd != 1420 {
			t.Errorf("Preview = (%f, %f)", st.PreviewStart, st.PreviewEnd)
		}
	})

	t.Run("intro and outro map", func(t *testing.T) {
		m := map[string]any{
			"intro": map[string]any{"start": 5.0, "end": 95.0},
			"outro": map[string]any{"start": 1200.0, "end": 1290.0},
		}
		st := decodeSkipTimes(m)
		if st == nil {
			t.Fatal("expected non-nil SkipTimes")
		}
		if st.OpStart != 5.0 || st.OpEnd != 95.0 {
			t.Errorf("Op = (%f, %f)", st.OpStart, st.OpEnd)
		}
		if st.EdStart != 1200.0 || st.EdEnd != 1290.0 {
			t.Errorf("Ed = (%f, %f)", st.EdStart, st.EdEnd)
		}
	})

	t.Run("empty or invalid", func(t *testing.T) {
		if st := decodeSkipTimes(nil); st != nil {
			t.Errorf("nil map = %+v, want nil", st)
		}
		m := map[string]any{
			"intro": map[string]any{"start": 100, "end": 50}, // invalid: end <= start
		}
		if st := decodeSkipTimes(m); st != nil {
			t.Errorf("invalid segment = %+v, want nil", st)
		}
	})
}

func TestMiruroResolveSourceWithSkipTimes(t *testing.T) {
	tracksWithSkipsChunk := `{"type":"chunk","id":2,"data":[{"episodeNumber":1,"tracks":1,"providerOrder":2},[3],["bee"],{"track":4,"providers":5},"ssub",[6],{"provider":7,"skipTimes":8,"servers":9,"subtitles":20},"bee",[26,30],[10],{"server":11,"headers":12,"streams":14,"embed":19},"Vidstream-1",{"Referer":13},"https://megaplay.buzz/",[15],{"url":16,"format":17,"quality":18},"https://cdn.example.com/master.m3u8?token=abc","hls","",null,[21],{"language":22,"label":23,"file":24,"default":25},"en","English","https://cdn.example.com/en.vtt",true,{"kind":27,"start":28,"end":29},"intro",12.5,102.5,{"kind":31,"start":32,"end":33},"outro",1350,1440]}`
	mux := http.NewServeMux()
	mux.HandleFunc("/search/__data.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, searchFixture)
	})
	mux.HandleFunc("/watch/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/x/") {
			fmt.Fprint(w, `{"type":"redirect","location":"/watch/SHOWID/naruto?ep=1"}`)
			return
		}
		fmt.Fprint(w, `{"type":"data","nodes":[{"type":"data","data":[0]}]}`+"\n"+episodesChunk+"\n"+tracksWithSkipsChunk+"\n")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c, err := NewClientWithBases(srv.URL, srv.URL+"/graphql")
	if err != nil {
		t.Fatalf("NewClientWithBases: %v", err)
	}

	sources, err := c.ResolveSource(context.Background(), "20", provider.Episode{ID: "watch/miruro/SHOWID/naruto/1/sub", Episode: 1, Audio: provider.AudioSub})
	if err != nil {
		t.Fatalf("ResolveSource: %v", err)
	}
	if len(sources) == 0 {
		t.Fatal("expected at least 1 source")
	}
	src := sources[0]
	if src.SkipTimes == nil {
		t.Fatal("expected SkipTimes on resolved source")
	}
	if src.SkipTimes.OpStart != 12.5 || src.SkipTimes.OpEnd != 102.5 {
		t.Errorf("OpStart/OpEnd = (%f, %f), want (12.5, 102.5)", src.SkipTimes.OpStart, src.SkipTimes.OpEnd)
	}
	if src.SkipTimes.EdStart != 1350 || src.SkipTimes.EdEnd != 1440 {
		t.Errorf("EdStart/EdEnd = (%f, %f), want (1350, 1440)", src.SkipTimes.EdStart, src.SkipTimes.EdEnd)
	}
}
