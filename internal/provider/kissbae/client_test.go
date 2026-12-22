package kissbae

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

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
	c, err := NewClientWithHTTPClient(tmdb.NewKeyPool([]string{"k"}), "https://kissbae.com", &http.Client{Transport: tr})
	if err != nil {
		t.Fatalf("NewClientWithHTTPClient: %v", err)
	}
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

func (tr *testTransport) count(key string) int {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.calls[key]
}

func TestMetadata(t *testing.T) {
	c, _ := newTestClient(t, map[string]routeFunc{})
	if c.Name() != "kissbae" || c.Alias() != "KissBae" {
		t.Fatalf("identity = %q / %q", c.Name(), c.Alias())
	}
	modes := c.Modes()
	if len(modes) != 2 || modes[0].Name != provider.ModeMovies || modes[1].Name != provider.ModeTV {
		t.Fatalf("modes = %+v", modes)
	}
}

func TestResolveTVCollectsAllEmbeds(t *testing.T) {
	const vidozenEmbed = "https://vidozen.xyz/e/dead-end-job-2026-episode-2/"
	var searchQuery string
	c, tr := newTestClient(t, map[string]routeFunc{
		"api.themoviedb.org/3/tv/289517": func(r *http.Request) (int, string) {
			return 200, `{"name":"Dead-End Job"}`
		},
		"kissbae.com/api/search": func(r *http.Request) (int, string) {
			searchQuery = r.URL.Query().Get("q")
			return 200, `{"results":[{"slug":"dead-end-job-289517"}]}`
		},
		"kissbae.com/watch/dead-end-job-289517": func(r *http.Request) (int, string) {
			if got := r.URL.Query().Get("ep"); got != "2" {
				t.Errorf("ep query = %q, want 2", got)
			}
			return 200, `"initialEpisodeNumber\":2,"servers":[{"embedUrl":"https://unsupported.example/embed/1"},` +
				`{"embedUrl":"` + vidozenEmbed + `"},{"embedUrl":"https://vidbolt.pro/embed/tv/289517/1/2?autoPlay=true"}]`
		},
		"vidozen.xyz/e/dead-end-job-2026-episode-2/": func(r *http.Request) (int, string) {
			return 200, `<html><script>window.VZ={"src":"https://v.vidozen.xyz/p/master.m3u8","type":"hls","subs":[` +
				`{"label":"English","lang":"en","src":"https://v.vidozen.xyz/s/en.vtt","default":true},` +
				`{"label":"Spanish","lang":"es","src":"https://v.vidozen.xyz/s/es.vtt","default":false}]};</script></html>`
		},
		"vidbolt.pro/embed/tv/289517/1/2": func(r *http.Request) (int, string) {
			return 200, `<script>window.__vbTok="tok";</script>`
		},
		"vidbolt.pro/api/resolve": func(r *http.Request) (int, string) {
			return 200, `{"stream":{"sources":[{"url":"https://api.vidbolt.cymru/d/tv.m3u8","kind":"hls","quality":"Auto"}]}}`
		},
	})

	sources, err := c.ResolveSource(context.Background(), "289517", provider.Episode{Season: 1, Episode: 2, TMDBID: 289517})
	if err != nil {
		t.Fatalf("ResolveSource: %v", err)
	}
	if len(sources) != 2 {
		t.Fatalf("sources = %d, want both embeds", len(sources))
	}
	src := sources[0]
	if src.URL != "https://v.vidozen.xyz/p/master.m3u8" || src.Type != provider.SourceTypeHLS {
		t.Errorf("source = %+v", src)
	}
	if src.Backend != "Vidozen" || src.Quality != "Auto" {
		t.Errorf("backend/quality = %q / %q", src.Backend, src.Quality)
	}
	if len(src.Subtitles) != 2 {
		t.Fatalf("subtitles = %+v", src.Subtitles)
	}
	if src.Subtitles[0].Language != "en" || !src.Subtitles[0].Default || src.Subtitles[1].Language != "es" {
		t.Errorf("subtitles = %+v", src.Subtitles)
	}
	if sources[1].URL != "https://api.vidbolt.cymru/d/tv.m3u8" || sources[1].Backend != "VidBolt" {
		t.Errorf("second source = %+v", sources[1])
	}
	if searchQuery != "Dead-End Job" {
		t.Errorf("search query = %q", searchQuery)
	}
	if got := tr.count("vidbolt.pro/embed/tv/289517/1/2"); got != 1 {
		t.Errorf("vidbolt embed calls = %d, want 1", got)
	}
}

func TestResolveTVVidboltFallbackWithSubtitles(t *testing.T) {
	const vbEmbed = "https://vidbolt.pro/embed/tv/200709/1/3?autoPlay=true"
	const vbMaster = "https://api.vidbolt.cymru/d/master.m3u8"
	c, tr := newTestClient(t, map[string]routeFunc{
		"api.themoviedb.org/3/tv/200709": func(r *http.Request) (int, string) {
			return 200, `{"name":"Weak Hero Class 1"}`
		},
		"kissbae.com/api/search": func(r *http.Request) (int, string) {
			if r.URL.Query().Get("q") == "Weak Hero" {
				return 200, `{"results":[{"slug":"weak-hero-200709"}]}`
			}
			return 200, `{"results":[]}`
		},
		"kissbae.com/watch/weak-hero-200709": func(r *http.Request) (int, string) {
			if got := r.URL.Query().Get("ep"); got != "3" {
				t.Errorf("ep query = %q, want 3", got)
			}
			return 200, `"initialEpisodeNumber\":3,"servers":[{"embedUrl":"` + vbEmbed + `"}]`
		},
		"vidbolt.pro/embed/tv/200709/1/3": func(r *http.Request) (int, string) {
			return 200, `<script>window.__vbTok="tok123";</script>`
		},
		"vidbolt.pro/api/resolve": func(r *http.Request) (int, string) {
			q := r.URL.Query()
			if q.Get("type") != "tv" || q.Get("id") != "200709" || q.Get("season") != "1" ||
				q.Get("episode") != "3" || q.Get("hevc") != "" {
				t.Errorf("resolve query = %s", r.URL.RawQuery)
			}
			if r.Header.Get("x-vb-token") != "tok123" || r.Header.Get("Referer") != vbEmbed ||
				r.Header.Get("Origin") != "https://vidbolt.pro" || r.Header.Get("Sec-Ch-Ua") == "" {
				t.Errorf("resolve headers = %v", r.Header)
			}
			master := "#EXTM3U\n#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"subs\",LANGUAGE=\"en\",NAME=\"English\",DEFAULT=NO,URI=\"subs/en-1/index.m3u8\"\n" +
				"#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"subs\",LANGUAGE=\"en\",NAME=\"English [CC]\",DEFAULT=NO,URI=\"subs/en-cc-1/index.m3u8\""
			return 200, fmt.Sprintf(`{"stream":{"sources":[{"url":%q,"kind":"hls","quality":"Auto","master":%q}]}}`, vbMaster, master)
		},
		"api.vidbolt.cymru/d/subs/en-1/index.m3u8": func(r *http.Request) (int, string) {
			if r.Header.Get("Referer") != "https://vidbolt.pro/" {
				t.Errorf("subtitle playlist referer = %q", r.Header.Get("Referer"))
			}
			return 200, "#EXTM3U\n#EXTINF:99999.0,\nhttps://img.vidbolt.cymru/d/subs/en-1/00000.vtt\n#EXT-X-ENDLIST"
		},
		"api.vidbolt.cymru/d/subs/en-cc-1/index.m3u8": func(r *http.Request) (int, string) {
			return 404, "missing"
		},
	})

	episode := provider.Episode{Season: 1, Episode: 3, TMDBID: 200709}
	sources, err := c.ResolveSource(context.Background(), "200709", episode)
	if err != nil {
		t.Fatalf("ResolveSource: %v", err)
	}
	if len(sources) != 1 {
		t.Fatalf("sources = %d, want 1", len(sources))
	}
	src := sources[0]
	if src.URL != vbMaster || src.Type != provider.SourceTypeHLS || src.Backend != "VidBolt" {
		t.Errorf("source = %+v", src)
	}
	if src.Referer != "https://vidbolt.pro/" || !src.SuppressOrigin {
		t.Errorf("source headers = referer %q suppress %v", src.Referer, src.SuppressOrigin)
	}
	if len(src.Subtitles) != 1 {
		t.Fatalf("subtitles = %+v", src.Subtitles)
	}
	sub := src.Subtitles[0]
	if sub.URL != "https://img.vidbolt.cymru/d/subs/en-1/00000.vtt" || sub.Language != "en" || !sub.Default || sub.Referer != "https://vidbolt.pro/" {
		t.Errorf("subtitle = %+v", sub)
	}

	if got := tr.count("api.themoviedb.org/3/tv/200709"); got != 1 {
		t.Errorf("tmdb title fetched %d times, want 1", got)
	}
	searchCalls := tr.count("kissbae.com/api/search")
	if searchCalls != 3 {
		t.Errorf("search attempts = %d, want 3 (3-word title trimmed to match)", searchCalls)
	}
	if _, err := c.ResolveSource(context.Background(), "200709", episode); err != nil {
		t.Fatalf("second resolve: %v", err)
	}
	if got := tr.count("api.themoviedb.org/3/tv/200709"); got != 1 {
		t.Errorf("tmdb title fetched %d times after cache, want 1", got)
	}
	if got := tr.count("kissbae.com/api/search"); got != searchCalls {
		t.Errorf("search refetched after cache: %d -> %d", searchCalls, got)
	}
}

func TestResolveMovieUsesMovieRoute(t *testing.T) {
	c, _ := newTestClient(t, map[string]routeFunc{
		"api.themoviedb.org/3/movie/961214": func(r *http.Request) (int, string) {
			return 200, `{"title":"Reawakened Man"}`
		},
		"kissbae.com/api/search": func(r *http.Request) (int, string) {
			return 200, `{"results":[{"slug":"reawakened-man-movie-961214"}]}`
		},
		"kissbae.com/watch/reawakened-man-movie-961214": func(r *http.Request) (int, string) {
			if r.URL.RawQuery != "" {
				t.Errorf("movie watch query = %q, want empty", r.URL.RawQuery)
			}
			return 200, `"initialEpisodeNumber\":1,"servers":[{"embedUrl":"https://vidbolt.pro/embed/movie/961214?autoPlay=true"}]`
		},
		"vidbolt.pro/embed/movie/961214": func(r *http.Request) (int, string) {
			return 200, `<script>window.__vbTok="tok-movie";</script>`
		},
		"vidbolt.pro/api/resolve": func(r *http.Request) (int, string) {
			q := r.URL.Query()
			if q.Get("type") != "movie" || q.Get("id") != "961214" || q.Get("season") != "" || q.Get("episode") != "" {
				t.Errorf("movie resolve query = %s", r.URL.RawQuery)
			}
			return 200, `{"stream":{"sources":[{"url":"https://api.vidbolt.cymru/d/movie.m3u8","kind":"hls","quality":"Auto"}]}}`
		},
	})

	sources, err := c.ResolveSource(context.Background(), "961214", provider.Episode{TMDBID: 961214})
	if err != nil {
		t.Fatalf("ResolveSource: %v", err)
	}
	if len(sources) != 1 || sources[0].URL != "https://api.vidbolt.cymru/d/movie.m3u8" {
		t.Fatalf("sources = %+v", sources)
	}
}

func TestResolveEpisodeMismatchReturnsNoSources(t *testing.T) {
	c, tr := newTestClient(t, map[string]routeFunc{
		"api.themoviedb.org/3/tv/93405": func(r *http.Request) (int, string) {
			return 200, `{"name":"Squid Game"}`
		},
		"kissbae.com/api/search": func(r *http.Request) (int, string) {
			return 200, `{"results":[{"slug":"squid-game-93405"}]}`
		},
		"kissbae.com/watch/squid-game-93405": func(r *http.Request) (int, string) {
			return 200, `"initialEpisodeNumber\":1,"servers":[{"embedUrl":"https://vidozen.xyz/e/squid-game-episode-1/"}]`
		},
	})

	_, err := c.ResolveSource(context.Background(), "93405", provider.Episode{Season: 1, Episode: 7, TMDBID: 93405})
	if !errors.Is(err, provider.ErrNoSources) {
		t.Fatalf("err = %v, want ErrNoSources", err)
	}
	if tr.count("vidozen.xyz/e/squid-game-episode-1/") != 0 {
		t.Error("mismatched episode must not resolve the redirected episode")
	}
}

func TestResolveSeasonAboveOneReturnsNoSources(t *testing.T) {
	c, tr := newTestClient(t, map[string]routeFunc{})
	_, err := c.ResolveSource(context.Background(), "93405", provider.Episode{Season: 2, Episode: 1, TMDBID: 93405})
	if !errors.Is(err, provider.ErrNoSources) {
		t.Fatalf("err = %v, want ErrNoSources", err)
	}
	if len(tr.calls) != 0 {
		t.Errorf("season guard made requests: %v", tr.calls)
	}
}

func TestResolveVidboltNullStreamReturnsNoSources(t *testing.T) {
	c, _ := newTestClient(t, map[string]routeFunc{
		"api.themoviedb.org/3/movie/961214": func(r *http.Request) (int, string) {
			return 200, `{"title":"Reawakened Man"}`
		},
		"kissbae.com/api/search": func(r *http.Request) (int, string) {
			return 200, `{"results":[{"slug":"reawakened-man-movie-961214"}]}`
		},
		"kissbae.com/watch/reawakened-man-movie-961214": func(r *http.Request) (int, string) {
			return 200, `"servers":[{"embedUrl":"https://vidbolt.pro/embed/movie/961214?autoPlay=true"}]`
		},
		"vidbolt.pro/embed/movie/961214": func(r *http.Request) (int, string) {
			return 200, `<script>window.__vbTok="tok-movie";</script>`
		},
		"vidbolt.pro/api/resolve": func(r *http.Request) (int, string) {
			return 200, `{"stream":null}`
		},
	})
	_, err := c.ResolveSource(context.Background(), "961214", provider.Episode{TMDBID: 961214})
	if !errors.Is(err, provider.ErrNoSources) {
		t.Fatalf("err = %v, want ErrNoSources", err)
	}
}

func TestResolveVidzen(t *testing.T) {
	c, _ := newTestClient(t, map[string]routeFunc{
		"api.themoviedb.org/3/tv/256726": func(r *http.Request) (int, string) {
			return 200, `{"name":"Tantara"}`
		},
		"kissbae.com/api/search": func(r *http.Request) (int, string) {
			return 200, `{"results":[{"slug":"tantara-256726"}]}`
		},
		"kissbae.com/watch/tantara-256726": func(r *http.Request) (int, string) {
			return 200, `"initialEpisodeNumber":1,"servers":[{"embedUrl":"https://vidzen.fun/tv/256726/1/1"}]`
		},
		"vidzen.fun/tv/256726/1/1": func(r *http.Request) (int, string) {
			return 200, `<html>{"apiToken":"jwt123"}</html>`
		},
		"vidzen.fun/api/sources": func(r *http.Request) (int, string) {
			q := r.URL.Query()
			if q.Get("token") != "jwt123" || q.Get("type") != "tv" || q.Get("id") != "256726" || q.Get("season") != "1" || q.Get("episode") != "1" {
				t.Errorf("vidzen query = %s", r.URL.RawQuery)
			}
			switch q.Get("server") {
			case "proxima":
				return 200, `{"provider":"proxima","sources":[{"rawUrl":"https://cdn.example/hls/master.m3u8","type":"hls","quality":"1080p","dub":"English","label":"English"}],"subtitles":[{"url":"https://sub.example/en.vtt","language":"en","label":"English"}]}`
			case "earth":
				return 200, `{"provider":"earth","sources":[{"rawUrl":"https://cdn.example/hls/720.mp4","type":"mp4","quality":"720p","dub":"Japanese"}],"subtitles":[{"url":"https://sub.example/ja.vtt","language":"ja","label":"Japanese"}]}`
			default:
				return 200, `{"provider":"` + q.Get("server") + `","sources":[]}`
			}
		},
	})

	sources, err := c.ResolveSource(context.Background(), "256726", provider.Episode{Season: 1, Episode: 1, TMDBID: 256726})
	if err != nil {
		t.Fatalf("ResolveSource: %v", err)
	}
	if len(sources) != 2 {
		t.Fatalf("sources = %+v", sources)
	}
	src := sources[0]
	if src.URL != "https://cdn.example/hls/master.m3u8" || src.Type != provider.SourceTypeHLS || src.Height != 1080 {
		t.Fatalf("source = %+v", src)
	}
	if src.Backend != "VidZen English" {
		t.Fatalf("backend = %q", src.Backend)
	}
	if len(src.Subtitles) != 2 || src.Subtitles[0].URL != "https://sub.example/en.vtt" || src.Subtitles[0].Language != "en" ||
		src.Subtitles[1].URL != "https://sub.example/ja.vtt" || src.Subtitles[1].Language != "ja" {
		t.Fatalf("subs = %+v", src.Subtitles)
	}
	second := sources[1]
	if second.URL != "https://cdn.example/hls/720.mp4" || second.Height != 720 || second.Backend != "VidZen Japanese" {
		t.Fatalf("second source = %+v", second)
	}
}

func TestResolveVidly(t *testing.T) {
	plain := `{"provider":{"id":"orbit"},"streams":[{"url":"https://api.rousav.tech/main.m3u8","type":"hls","quality":"1080p","label":"Edge"}]}`
	enc := encryptVidlyForTest(plain)
	c, _ := newTestClient(t, map[string]routeFunc{
		"api.themoviedb.org/3/tv/256726": func(r *http.Request) (int, string) {
			return 200, `{"name":"Tantara"}`
		},
		"kissbae.com/api/search": func(r *http.Request) (int, string) {
			return 200, `{"results":[{"slug":"tantara-256726"}]}`
		},
		"kissbae.com/watch/tantara-256726": func(r *http.Request) (int, string) {
			return 200, `"initialEpisodeNumber":1,"servers":[{"embedUrl":"https://vidly.pro/embed/tv/256726/1/1"}]`
		},
		"vidly.pro/embed/tv/256726/1/1": func(r *http.Request) (int, string) {
			return 200, `<html>{"token":"tok.ly"}</html>`
		},
		"vidly.pro/api/sources": func(r *http.Request) (int, string) {
			q := r.URL.Query()
			if q.Get("t") != "tok.ly" || q.Get("kind") != "tv" || q.Get("tmdb") != "256726" || q.Get("s") != "1" || q.Get("e") != "1" {
				t.Errorf("vidly query = %s", r.URL.RawQuery)
			}
			return 200, enc
		},
	})

	sources, err := c.ResolveSource(context.Background(), "256726", provider.Episode{Season: 1, Episode: 1, TMDBID: 256726})
	if err != nil {
		t.Fatalf("ResolveSource: %v", err)
	}
	if len(sources) != 1 || sources[0].URL != "https://api.rousav.tech/main.m3u8" || sources[0].Height != 1080 {
		t.Fatalf("sources = %+v", sources)
	}
	if !strings.Contains(sources[0].Backend, "VidLy") {
		t.Fatalf("backend = %q", sources[0].Backend)
	}
}

func encryptVidlyForTest(plain string) string {
	key := []byte("vY7#qL2!mZ9@wK4$")
	nonce := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}
	data := []byte(plain)
	var state [4]uint32
	for n := 0; n < 4; n++ {
		s := 0x811c9dc5 ^ uint32(0x9e3779b9*n)
		for i := 0; i < len(key); i++ {
			s = (s ^ uint32(key[i])) * 0x1000193
		}
		for i := 0; i < len(nonce); i++ {
			s = (s ^ uint32(nonce[i])) * 0x1000193
		}
		state[n] = s
	}
	var stream uint32
	for i := 0; i < len(data); i++ {
		if i&3 == 0 {
			e := state[0] + state[1]
			state[0] = state[1] ^ (state[1] >> 9)
			state[1] = state[2] + (state[2] << 3)
			state[3]++
			e += state[3]
			state[2] = (state[2]<<21 | state[2]>>11) + e
			stream = e
		}
		data[i] ^= byte((stream >> uint((i&3)*8)) & 0xff)
	}
	raw := append(append([]byte{}, nonce...), data...)
	return "v1." + base64.RawURLEncoding.EncodeToString(raw)
}

func TestResolveVidlux(t *testing.T) {
	plain := `{"server":"nebula","streams":[{"file":"/api/vixsrc-proxy?url=https%3A%2F%2Fcdn.example%2Fm.m3u8","type":"hls","quality":"auto","title":"Nebula"}],"captions":[{"label":"English","language":"en","file":"https://sub.example/en.vtt"}]}`
	enc := encryptVidluxForTest(t, plain)
	c, _ := newTestClient(t, map[string]routeFunc{
		"api.themoviedb.org/3/movie/550": func(r *http.Request) (int, string) {
			return 200, `{"title":"Fight Club"}`
		},
		"kissbae.com/api/search": func(r *http.Request) (int, string) {
			return 200, `{"results":[{"slug":"fight-club-550"}]}`
		},
		"kissbae.com/watch/fight-club-550": func(r *http.Request) (int, string) {
			return 200, `"servers":[{"embedUrl":"https://vidlux.xyz/embed/movie/550"}]`
		},
		"vidlux.xyz/embed/movie/550": func(r *http.Request) (int, string) {
			return 200, `<html>{"requestToken":"rtok"}</html>`
		},
		"vidlux.xyz/api/extract/nebula": func(r *http.Request) (int, string) {
			q := r.URL.Query()
			if q.Get("id") != "550" || q.Get("type") != "movie" || q.Get("_t") != "rtok" {
				t.Errorf("vidlux query = %s", r.URL.RawQuery)
			}
			return 200, `{"encrypted":true,"data":"` + enc + `"}`
		},
		"vidlux.xyz/api/extract/astra": func(r *http.Request) (int, string) {
			return 200, `{"server":"astra","streams":[{"file":"https://cdn.example/astra.m3u8","type":"hls","quality":"720p"}],"captions":[]}`
		},
	})

	sources, err := c.ResolveSource(context.Background(), "550", provider.Episode{TMDBID: 550})
	if err != nil {
		t.Fatalf("ResolveSource: %v", err)
	}
	if len(sources) != 2 {
		t.Fatalf("sources = %+v", sources)
	}
	byBackend := make(map[string]provider.MediaSource, len(sources))
	for _, source := range sources {
		byBackend[source.Backend] = source
	}
	src, ok := byBackend["VidLux nebula"]
	if !ok || !strings.HasPrefix(src.URL, "https://vidlux.xyz/api/vixsrc-proxy?") {
		t.Fatalf("nebula source = %+v, %v", src, ok)
	}
	if len(src.Subtitles) != 1 || src.Subtitles[0].Language != "en" {
		t.Fatalf("subs = %+v", src.Subtitles)
	}
	if astra, ok := byBackend["VidLux astra"]; !ok || astra.URL != "https://cdn.example/astra.m3u8" {
		t.Fatalf("astra source = %+v, %v", astra, ok)
	}
}

func encryptVidluxForTest(t *testing.T, plain string) string {
	t.Helper()
	key := sha256.Sum256([]byte("vidlux-stream-encryption-2026-secure-key"))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}
	out := gcm.Seal(nil, nonce, []byte(plain), nil)
	return base64.StdEncoding.EncodeToString(append(append([]byte{}, nonce...), out...))
}
