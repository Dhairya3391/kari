package flystream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"kari/internal/config"
	"kari/internal/provider"
	"kari/internal/tmdb"
)

type routeFunc func(*http.Request) (int, string)

type testTransport struct {
	t      *testing.T
	mu     sync.Mutex
	routes map[string]routeFunc
	calls  map[string]int
}

func newTestClient(t *testing.T, routes map[string]routeFunc) (*Client, *testTransport) {
	t.Helper()
	tr := &testTransport{t: t, routes: routes, calls: make(map[string]int)}
	c, err := NewClientWithHTTPClient(tmdb.NewKeyPool([]string{"k"}), config.FlyStreamBase, &http.Client{Transport: tr})
	if err != nil {
		t.Fatalf("NewClientWithHTTPClient: %v", err)
	}
	// prevent live Anubis solve during unit tests
	c.anubisCookie = "test=1"
	c.anubisExpires = time.Now().Add(time.Hour)
	return c, tr
}

func (tr *testTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	key := req.URL.Host + req.URL.Path
	tr.mu.Lock()
	route := tr.routes[key]
	if route != nil {
		tr.calls[key]++
	}
	tr.mu.Unlock()
	if route == nil {
		return nil, fmt.Errorf("unexpected request %s %s", req.Method, req.URL.String())
	}
	code, body := route(req)
	return &http.Response{
		StatusCode: code,
		Status:     http.StatusText(code),
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

var reHex32 = regexp.MustCompile(`^[0-9a-f]{32}$`)

func TestMetadata(t *testing.T) {
	c, _ := newTestClient(t, map[string]routeFunc{})
	if c.Name() != "flystream" || c.Alias() != "FlyStream" {
		t.Fatalf("identity = %q / %q", c.Name(), c.Alias())
	}
	modes := c.Modes()
	if len(modes) != 3 {
		t.Fatalf("modes = %+v", modes)
	}
	want := map[provider.ContentType]bool{
		provider.ModeMovies:  true,
		provider.ModeTV:      true,
		provider.ModeCartoon: true,
	}
	for _, mode := range modes {
		if !want[mode.Name] || mode.Priority != 2 {
			t.Errorf("unexpected mode %+v", mode)
		}
	}
}

func TestResolveMovie(t *testing.T) {
	var gotQuery map[string]string
	var gotHeaders http.Header
	c, _ := newTestClient(t, map[string]routeFunc{
		"api.themoviedb.org/3/movie/27205": func(r *http.Request) (int, string) {
			return 200, `{"title":"Inception"}`
		},
		"flystream.net/api/playback-search": func(r *http.Request) (int, string) {
			q := r.URL.Query()
			gotQuery = map[string]string{
				"type":     q.Get("type"),
				"title":    q.Get("title"),
				"tmdbId":   q.Get("tmdbId"),
				"viewerId": q.Get("viewerId"),
				"season":   q.Get("season"),
				"episode":  q.Get("episode"),
			}
			gotHeaders = r.Header.Clone()
			return 200, `{"streams":[
				{"url":"/source-hls/abc/master.m3u8","quality":"1080p","videoCodec":"h264","name":"Main","sourceBucket":"s1"},
				{"url":"https://cdn.example.test/4k/index.m3u8","quality":"2160p","videoCodec":"hevc","title":"UHD","sourceBucket":"s2"},
				{"url":"https://cdn.example.test/4k/index.m3u8?token=abc","quality":"2160p"},
				{"url":"ftp://bad.example.test/x.mp4","quality":"720p"},
				{"url":"","quality":"720p"},
				"not-an-object",
				{"url":"https://cdn.example.test/auto.m3u8","name":"Auto"}
			]}`
		},
	})

	sources, err := c.ResolveSource(context.Background(), "27205", provider.Episode{TMDBID: 27205})
	if err != nil {
		t.Fatalf("ResolveSource: %v", err)
	}
	if len(sources) != 3 {
		t.Fatalf("sources = %d, want 3: %+v", len(sources), sources)
	}
	if gotQuery["type"] != provider.MediaTypeMovie || gotQuery["title"] != "Inception" ||
		gotQuery["tmdbId"] != "27205" || !reHex32.MatchString(gotQuery["viewerId"]) {
		t.Errorf("query = %+v", gotQuery)
	}
	if gotQuery["season"] != "" || gotQuery["episode"] != "" {
		t.Errorf("movie query must omit season/episode: %+v", gotQuery)
	}
	if got := gotHeaders.Get("Referer"); got != config.FlyStreamBase+"/movie/27205" {
		t.Errorf("Referer = %q", got)
	}
	if got := gotHeaders.Get("Accept"); got != "application/json" {
		t.Errorf("Accept = %q", got)
	}
	if got := gotHeaders.Get("User-Agent"); got != config.DesktopUserAgent {
		t.Errorf("User-Agent = %q", got)
	}

	byURL := make(map[string]provider.MediaSource, len(sources))
	for _, source := range sources {
		byURL[source.URL] = source
		if source.Type != provider.SourceTypeHLS {
			t.Errorf("source %s type = %q, want hls", source.URL, source.Type)
		}
		if source.Referer != config.FlyStreamBase+"/" || source.UserAgent != config.DesktopUserAgent {
			t.Errorf("source %s headers = referer %q ua %q", source.URL, source.Referer, source.UserAgent)
		}
		if !source.SuppressOrigin {
			t.Errorf("source %s must suppress derived Origin", source.URL)
		}
	}
	first := byURL[config.FlyStreamBase+"/source-hls/abc/master.m3u8"]
	if first.Quality != "1080p" || first.Height != 1080 || first.Backend != "Main" {
		t.Errorf("first source = %+v", first)
	}
	second := byURL["https://cdn.example.test/4k/index.m3u8"]
	if second.Quality != "2160p" || second.Height != 2160 || second.Backend != "UHD" {
		t.Errorf("second source = %+v", second)
	}
	auto := byURL["https://cdn.example.test/auto.m3u8"]
	if auto.Quality != "Auto" || auto.Height != 0 || auto.Backend != "Auto" {
		t.Errorf("auto source = %+v", auto)
	}
}

func TestSourceLabel(t *testing.T) {
	cases := []struct {
		name string
		item streamItem
		want string
	}{
		{name: "slot and name", item: streamItem{Name: "Fight Club · 2160p", ServerSlot: "A"}, want: "Server A · Fight Club · 2160p"},
		{name: "slot and title fallback", item: streamItem{Title: " UHD ", ServerSlot: "b"}, want: "Server B · UHD"},
		{name: "slot only", item: streamItem{ServerSlot: "C"}, want: "Server C"},
		{name: "name only", item: streamItem{Name: "  Auto  "}, want: "Auto"},
		{name: "empty", item: streamItem{}, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sourceLabel(tc.item); got != tc.want {
				t.Errorf("sourceLabel(%+v) = %q, want %q", tc.item, got, tc.want)
			}
		})
	}
}

func TestResolveTV(t *testing.T) {
	var gotQuery map[string]string
	c, _ := newTestClient(t, map[string]routeFunc{
		"api.themoviedb.org/3/tv/1396": func(r *http.Request) (int, string) {
			return 200, `{"name":"Breaking Bad"}`
		},
		"flystream.net/api/playback-search": func(r *http.Request) (int, string) {
			q := r.URL.Query()
			gotQuery = map[string]string{
				"type":    q.Get("type"),
				"title":   q.Get("title"),
				"tmdbId":  q.Get("tmdbId"),
				"season":  q.Get("season"),
				"episode": q.Get("episode"),
			}
			return 200, `{"streams":[{"url":"/source-hls/tv/master.m3u8","quality":"720p","name":"S1"}]}`
		},
	})

	sources, err := c.ResolveSource(context.Background(), "1396", provider.Episode{Season: 2, Episode: 5, TMDBID: 1396})
	if err != nil {
		t.Fatalf("ResolveSource: %v", err)
	}
	if len(sources) != 1 {
		t.Fatalf("sources = %+v", sources)
	}
	if gotQuery["type"] != provider.MediaTypeTV || gotQuery["title"] != "Breaking Bad" ||
		gotQuery["tmdbId"] != "1396" || gotQuery["season"] != "2" || gotQuery["episode"] != "5" {
		t.Errorf("query = %+v", gotQuery)
	}
}

func TestResolveStatuses(t *testing.T) {
	tests := []struct {
		name    string
		code    int
		body    string
		wantErr error
	}{
		{name: "blocked", code: http.StatusForbidden, wantErr: provider.ErrBlocked},
		{name: "rate limited", code: http.StatusTooManyRequests, wantErr: provider.ErrRateLimited},
		{name: "not found", code: http.StatusNotFound, wantErr: provider.ErrNoSources},
		{name: "html challenge", code: http.StatusOK, body: "<!doctype html><title>Making sure you're not a bot!</title>", wantErr: provider.ErrBlocked},
		{name: "json refusal", code: http.StatusOK, body: `{"error":"Playback unavailable","reauth":"session","notice":"blocked"}`, wantErr: provider.ErrBlocked},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := newTestClient(t, map[string]routeFunc{
				"api.themoviedb.org/3/movie/603": func(r *http.Request) (int, string) {
					return 200, `{"title":"The Matrix"}`
				},
				"flystream.net/api/playback-search": func(r *http.Request) (int, string) {
					if tt.body != "" {
						return tt.code, tt.body
					}
					return tt.code, `{}`
				},
			})
			_, err := c.ResolveSource(context.Background(), "603", provider.Episode{TMDBID: 603})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestResolveContinuesWhenTitleLookupFails(t *testing.T) {
	var gotTitle string
	var gotTitlePresent bool
	c, _ := newTestClient(t, map[string]routeFunc{
		"api.themoviedb.org/3/movie/603": func(r *http.Request) (int, string) {
			return http.StatusInternalServerError, `{}`
		},
		"flystream.net/api/playback-search": func(r *http.Request) (int, string) {
			q := r.URL.Query()
			gotTitle = q.Get("title")
			gotTitlePresent = q.Has("title")
			return 200, `{"streams":[{"url":"https://cdn.example.test/matrix.m3u8","quality":"1080p"}]}`
		},
	})
	sources, err := c.ResolveSource(context.Background(), "603", provider.Episode{TMDBID: 603})
	if err != nil {
		t.Fatalf("ResolveSource: %v", err)
	}
	if len(sources) != 1 {
		t.Fatalf("sources = %+v", sources)
	}
	if !gotTitlePresent || gotTitle != "" {
		t.Errorf("title query = present %v, value %q; want present and empty", gotTitlePresent, gotTitle)
	}
}

func TestParseCoordinatesInvalidID(t *testing.T) {
	if _, _, _, _, err := parseCoordinates("nope", provider.Episode{}); err == nil {
		t.Fatal("expected invalid media ID error")
	}
}
