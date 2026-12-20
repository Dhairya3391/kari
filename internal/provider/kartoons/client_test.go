package kartoons

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"kari/internal/config"
	"kari/internal/provider"
	"kari/internal/tmdb"
)

func TestKartoonsMetadata(t *testing.T) {
	client, err := newClient(tmdb.NewKeyPool([]string{"key"}), "https://api.example/", "secret")
	if err != nil {
		t.Fatalf("newClient failed: %v", err)
	}
	if client.Name() != "kartoons" {
		t.Errorf("Name() = %q, want kartoons", client.Name())
	}
	if client.Alias() != "Kartoons" {
		t.Errorf("Alias() = %q, want Kartoons", client.Alias())
	}
	modes := client.Modes()
	if len(modes) != 3 {
		t.Fatalf("Modes() count = %d, want 3", len(modes))
	}
	for _, mode := range modes {
		if mode.Name != provider.ModeMovies && mode.Name != provider.ModeTV && mode.Name != provider.ModeCartoon {
			t.Errorf("unexpected mode %q", mode.Name)
		}
	}
	if _, err := newClient(tmdb.NewKeyPool([]string{"key"}), "", "secret"); err == nil {
		t.Fatal("newClient accepted an empty API base")
	}
	if _, err := newClient(tmdb.NewKeyPool([]string{"key"}), "https://api.example", ""); err == nil {
		t.Fatal("newClient accepted an empty token")
	}
}

func TestKartoonsResolvesTMDbMovieThroughCatalogMapping(t *testing.T) {
	var tmdbHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/api/stremio/") && r.URL.Query().Get("token") != "secret" {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		switch {
		case r.URL.Path == "/movie/550":
			tmdbHits.Add(1)
			fmt.Fprint(w, `{"title":"Fight Club","release_date":"1999-10-15","poster_path":"/poster.jpg"}`)
		case strings.HasPrefix(r.URL.Path, "/api/stremio/catalog/movie/kartoons_movies/search="):
			fmt.Fprint(w, `{"metas":[{"id":"kartoons:movie1","type":"movie","name":"Fight Club","poster":"https://image.tmdb.org/t/p/w500/poster.jpg","releaseInfo":"1999"}]}`)
		case r.URL.Path == "/api/stremio/stream/movie/kartoons:movie1.json":
			fmt.Fprint(w, `{"streams":[{"name":"Kartoons","title":"Fight Club","url":"https://api.kartoons.to/api/stremio/proxy/abc.m3u8","subtitles":[{"lang":"eng","url":"https://subs.example/fight.srt"}]}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := newClient(tmdb.NewKeyPool([]string{"test-key"}), server.URL+"/api/stremio", "secret")
	if err != nil {
		t.Fatalf("newClient failed: %v", err)
	}
	client.httpClient = server.Client()
	client.tmdbBase = server.URL

	sources, err := client.ResolveSource(context.Background(), "550", provider.Episode{TMDBID: 550})
	if err != nil {
		t.Fatalf("ResolveSource failed: %v", err)
	}
	if len(sources) != 1 {
		t.Fatalf("sources count = %d, want 1", len(sources))
	}
	source := sources[0]
	if source.URL != "https://api.kartoons.to/api/stremio/proxy/abc.m3u8" {
		t.Errorf("source URL = %q", source.URL)
	}
	if source.Type != provider.SourceTypeHLS {
		t.Errorf("source type = %q, want hls", source.Type)
	}
	if source.UserAgent != config.DesktopUserAgent {
		t.Errorf("source user agent = %q, want desktop user agent", source.UserAgent)
	}
	if len(source.Subtitles) != 1 || source.Subtitles[0].Language != "en" {
		t.Errorf("subtitles = %+v, want normalized English track", source.Subtitles)
	}

	if _, err := client.ResolveSource(context.Background(), "550", provider.Episode{TMDBID: 550}); err != nil {
		t.Fatalf("second ResolveSource failed: %v", err)
	}
	if got := tmdbHits.Load(); got != 1 {
		t.Errorf("TMDB hits = %d, want 1 from cached match", got)
	}
}

func TestKartoonsResolvesSeriesEpisodeBySeason(t *testing.T) {
	var streamID string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/tv/34391":
			fmt.Fprint(w, `{"name":"Marvel's Ultimate Spider-Man","first_air_date":"2012-04-01","poster_path":"/spidey.jpg"}`)
		case strings.HasPrefix(r.URL.Path, "/api/stremio/catalog/series/kartoons_shows/search="):
			fmt.Fprint(w, `{"metas":[{"id":"kartoons:series1","type":"series","name":"Marvel's Ultimate Spider-Man","poster":"https://image.tmdb.org/t/p/w500/spidey.jpg","releaseInfo":"2012-2017"}]}`)
		case r.URL.Path == "/api/stremio/meta/series/kartoons:series1.json":
			fmt.Fprint(w, `{"meta":{"videos":[{"id":"kartoons:ep1","title":"Great Power","season":1,"episode":1},{"id":"kartoons:ep2","title":"Great Responsibility","season":1,"episode":2}]}}`)
		case strings.HasPrefix(r.URL.Path, "/api/stremio/stream/series/"):
			streamID = strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/stremio/stream/series/"), ".json")
			fmt.Fprint(w, `{"streams":[{"name":"Kartoons","title":"Odelu - S1E2","url":"https://api.kartoons.to/api/stremio/proxy/ep2.m3u8"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := newClient(tmdb.NewKeyPool([]string{"test-key"}), server.URL+"/api/stremio", "secret")
	if err != nil {
		t.Fatalf("newClient failed: %v", err)
	}
	client.httpClient = server.Client()
	client.tmdbBase = server.URL

	sources, err := client.ResolveSource(context.Background(), "34391",
		provider.Episode{Season: 1, Episode: 2, TMDBID: 34391})
	if err != nil {
		t.Fatalf("ResolveSource failed: %v", err)
	}
	if len(sources) != 1 || sources[0].URL != "https://api.kartoons.to/api/stremio/proxy/ep2.m3u8" {
		t.Fatalf("sources = %+v, want episode 2 stream", sources)
	}
	if streamID != "kartoons:ep2" {
		t.Errorf("stream requested id = %q, want kartoons:ep2", streamID)
	}

	_, err = client.ResolveSource(context.Background(), "34391",
		provider.Episode{Season: 9, Episode: 9, TMDBID: 34391})
	if !errors.Is(err, provider.ErrNoSources) {
		t.Fatalf("missing episode error = %v, want ErrNoSources", err)
	}
}

func TestPickCatalogMatchRejectsWrongYearAndPrefersPoster(t *testing.T) {
	info := tmdbTitle{
		titles: []string{"Ultimate Spider-Man"},
		year:   "2012",
		poster: "exact.jpg",
	}
	items := []catalogItem{
		{ID: "wrong-year", Name: "Ultimate Spider-Man", Poster: "https://image.tmdb.org/t/p/w500/exact.jpg", ReleaseInfo: "2017"},
		{ID: "title-only", Name: "Ultimate Spider-Man", Poster: "https://image.tmdb.org/t/p/w500/other.jpg", ReleaseInfo: "2012"},
		{ID: "poster-match", Name: "Marvel's Ultimate Spider-Man", Poster: "https://image.tmdb.org/t/p/w500/exact.jpg", ReleaseInfo: "2012-2017"},
	}
	item, ok := pickCatalogMatch(info, items)
	if !ok || item.ID != "poster-match" {
		t.Fatalf("pickCatalogMatch() = %+v, %v; want poster-match", item, ok)
	}
}
