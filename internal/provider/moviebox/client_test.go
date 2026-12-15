package moviebox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"kari/internal/provider"
)

func TestMovieBoxModesAndMetadata(t *testing.T) {
	client, err := newClient([]string{"https://apig.inmoviebox.com"})
	if err != nil {
		t.Fatalf("newClient failed: %v", err)
	}
	if client.Name() != "moviebox" {
		t.Errorf("Name() = %q, want moviebox", client.Name())
	}
	if client.Alias() != "MovieBox" {
		t.Errorf("Alias() = %q, want MovieBox", client.Alias())
	}
	modes := client.Modes()
	if len(modes) != 2 {
		t.Fatalf("Modes() count = %d, want 2", len(modes))
	}
	for _, mode := range modes {
		if mode.Name != provider.ModeMovies && mode.Name != provider.ModeTV {
			t.Errorf("unexpected mode %q", mode.Name)
		}
		if mode.Priority != 2 {
			t.Errorf("mode %s priority = %d, want 2", mode.Name, mode.Priority)
		}
	}
}

func TestMovieBoxRejectsEmptyHosts(t *testing.T) {
	if _, err := newClient(nil); err == nil {
		t.Fatal("newClient(nil) should fail")
	}
	if _, err := newClient([]string{"", "   "}); err == nil {
		t.Fatal("newClient with blank hosts should fail")
	}
}

func TestMovieBoxEmptyIDsUseSentinels(t *testing.T) {
	client, err := newClient([]string{"https://apig.inmoviebox.com"})
	if err != nil {
		t.Fatalf("newClient failed: %v", err)
	}
	if _, err := client.FetchEpisodes(context.Background(), provider.SearchResult{ID: "  "}); !errors.Is(err, provider.ErrNoEpisodes) {
		t.Errorf("empty FetchEpisodes error = %v, want ErrNoEpisodes", err)
	}
	if _, err := client.ResolveSource(context.Background(), "", provider.Episode{}); !errors.Is(err, provider.ErrNoSources) {
		t.Errorf("empty ResolveSource error = %v, want ErrNoSources", err)
	}
}

func TestMovieBoxRefreshesTokenOnUnauthorized(t *testing.T) {
	var mu sync.Mutex
	logins := 0
	var searchTokens []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case endpointVisitorLogin:
			mu.Lock()
			logins++
			token := "guest-1"
			if logins > 1 {
				token = "guest-2"
			}
			mu.Unlock()
			_, _ = w.Write([]byte(`{"code":0,"data":{"token":"` + token + `"}}`))
		case endpointSearch:
			auth := r.Header.Get("Authorization")
			mu.Lock()
			searchTokens = append(searchTokens, auth)
			mu.Unlock()
			if auth != "Bearer guest-2" {
				http.Error(w, "stale token", http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"results":[{"subjects":[` +
				`{"subjectId":"1","subjectType":1,"title":"Avatar"}]}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := newClient([]string{srv.URL})
	if err != nil {
		t.Fatalf("newClient failed: %v", err)
	}
	results, err := client.Search(context.Background(), "avatar", provider.ModeMovies)
	if err != nil || len(results) != 1 {
		t.Fatalf("Search after token refresh = %v, %v", results, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if logins != 2 {
		t.Errorf("visitor logins = %d, want 2", logins)
	}
	if len(searchTokens) != 2 || searchTokens[0] != "Bearer guest-1" || searchTokens[1] != "Bearer guest-2" {
		t.Errorf("search bearer tokens = %v", searchTokens)
	}
}

func TestMovieBoxFailsOverToFallbackHost(t *testing.T) {
	var mu sync.Mutex
	primaryHits, fallbackHits := 0, 0
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		primaryHits++
		mu.Unlock()
		http.Error(w, "upstream down", http.StatusInternalServerError)
	}))
	defer primary.Close()
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		fallbackHits++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case endpointVisitorLogin:
			_, _ = w.Write([]byte(`{"code":0,"data":{"token":"guest-token"}}`))
		case endpointSearch:
			_, _ = w.Write([]byte(`{"code":0,"data":{"results":[{"subjects":[` +
				`{"subjectId":"1","subjectType":1,"title":"Avatar"}]}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fallback.Close()

	client, err := newClient([]string{primary.URL, fallback.URL})
	if err != nil {
		t.Fatalf("newClient failed: %v", err)
	}
	results, err := client.Search(context.Background(), "avatar", provider.ModeMovies)
	if err != nil || len(results) != 1 {
		t.Fatalf("Search via fallback = %v, %v", results, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if primaryHits != 2 || fallbackHits != 2 {
		t.Errorf("hits primary=%d fallback=%d, want 2 each (login + search)", primaryHits, fallbackHits)
	}
}

func TestMovieBoxDoesNotFailOverOnClientError(t *testing.T) {
	var mu sync.Mutex
	secondaryHits := 0
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case endpointVisitorLogin:
			_, _ = w.Write([]byte(`{"code":0,"data":{"token":"guest-token"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer primary.Close()
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		secondaryHits++
		mu.Unlock()
		http.Error(w, "should not be called", http.StatusBadGateway)
	}))
	defer secondary.Close()

	client, err := newClient([]string{primary.URL, secondary.URL})
	if err != nil {
		t.Fatalf("newClient failed: %v", err)
	}
	if _, err := client.Search(context.Background(), "avatar", provider.ModeMovies); err == nil {
		t.Fatal("Search should fail on primary 404")
	}
	mu.Lock()
	defer mu.Unlock()
	if secondaryHits != 0 {
		t.Errorf("secondary hits = %d, want 0 for a non-retryable 4xx", secondaryHits)
	}
}

func TestMovieBoxSearchReturnsUpstreamError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case endpointVisitorLogin:
			_, _ = w.Write([]byte(`{"code":0,"data":{"token":"guest-token"}}`))
		case endpointSearch:
			_, _ = w.Write([]byte(`{"code":42,"message":"blocked"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := newClient([]string{srv.URL})
	if err != nil {
		t.Fatalf("newClient failed: %v", err)
	}
	_, err = client.Search(context.Background(), "avatar", provider.ModeMovies)
	if err == nil || !strings.Contains(err.Error(), "upstream code 42: blocked") {
		t.Errorf("Search upstream error = %v", err)
	}
}

func TestMovieBoxSignRequest(t *testing.T) {
	got, err := signRequest(
		http.MethodGet,
		"/wefeed-mobile-bff/subject-api/play-info/v2?host=apig.inmoviebox.com&subjectId=123",
		"", "", 1700000000000,
	)
	if err != nil {
		t.Fatalf("signRequest failed: %v", err)
	}
	want := "1700000000000|2|/syg95rVEsK5LVrpKxWh/A=="
	if got != want {
		t.Errorf("GET signature = %q, want %q", got, want)
	}

	bodyMD5 := md5Hex(`{"keyword":"avatar"}`)
	got, err = signRequest(
		http.MethodPost,
		"/wefeed-mobile-bff/subject-api/search/v2?host=apig.inmoviebox.com",
		bodyMD5, "20", 1700000000000,
	)
	if err != nil {
		t.Fatalf("signRequest POST failed: %v", err)
	}
	want = "1700000000000|2|/MolmLW+YuxW3+r+YHBaEw=="
	if got != want {
		t.Errorf("POST signature = %q, want %q", got, want)
	}
}

func TestMovieBoxSearchEpisodesAndResolve(t *testing.T) {
	var mu sync.Mutex
	sawBearer := false
	sawSignature := false
	sawSeasonQuery := false
	sawResourceVip := false
	sawDummy := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			sawBearer = true
		}
		if strings.Contains(r.Header.Get("x-tr-signature"), "|2|") {
			sawSignature = true
		}
		mu.Unlock()
		switch r.URL.Path {
		case endpointVisitorLogin:
			_, _ = w.Write([]byte(`{"code":0,"data":{"token":"guest-token","userId":"1"}}`))
		case endpointSearch:
			if r.Method != http.MethodPost {
				http.Error(w, "method", http.StatusMethodNotAllowed)
				return
			}
			var req searchRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if req.SubjectType == 2 {
				_, _ = w.Write([]byte(`{"code":0,"data":{"results":[{"subjects":[` +
					`{"subjectId":"8085809417440184584","subjectType":2,"title":"Pati Patni Aur Panga [Hindi]","description":"Show","releaseDate":"2025-01-01","genre":"Drama","cover":{"url":"https://img.example/tv.jpg"}}]}]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"results":[{"subjects":[` +
				`{"subjectId":"1654274595068805784","subjectType":1,"title":"Avatar [Hindi]","description":"Film","releaseDate":"2009-12-18","genre":"Action, Adventure","cover":{"url":"https://img.example/avatar.jpg"}}]}]}}`))
		case endpointSeasonInfo:
			_, _ = w.Write([]byte(`{"code":0,"data":{"seasons":[` +
				`{"se":1,"maxEp":2,"allEp":""},{"se":2,"maxEp":2,"allEp":"1,3"}]}}`))
		case endpointPlayInfoV2:
			if r.URL.Query().Get("se") != "" {
				sawSeasonQuery = r.URL.Query().Get("se") == "1" && r.URL.Query().Get("ep") == "1"
				_, _ = w.Write([]byte(`{"code":0,"data":{"streams":[` +
					`{"id":"7254171955715528008","format":"DASH","url":"https://sbcdn3.hakunaymatata.com/low/720p/11640139/v1/596087/index.mpd?token=a","resolutions":"1080,720,480","duration":10690,"codecName":"hevc","signCookie":"Edge-Cache-Cookie=urlprefix=abc:sign=def:t=1"}]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"streams":[` +
				`{"id":"7254171955715528008","format":"DASH","url":"https://sbcdn3.hakunaymatata.com/low/480p/11640139/v1/596087/index.mpd","resolutions":"1080,720,480","duration":10690,"codecName":"hevc","signCookie":"Edge-Cache-Cookie=urlprefix=abc:sign=def:t=1"}]}}`))
		case endpointResourceV2:
			if r.URL.Query().Get("isVip") == "true" {
				sawResourceVip = true
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"list":[` +
				`{"resourceLink":"https://cdn.example.com/resource/h265/real.mp4?sign=x","resolution":480,"codecName":"hevc","resourceId":"999","se":0,"ep":0},` +
				`{"resourceLink":"https://macdn.aoneroom.com/other/dummy.mp4","resolution":1080,"codecName":"h264","resourceId":"1","se":0,"ep":0}]}}`))
		case endpointExtCaptions:
			_, _ = w.Write([]byte(`{"code":0,"data":{"extCaptions":[` +
				`{"lan":"en","lanName":"English","url":"https://sub.example/en.srt","size":"120"},` +
				`{"lan":"es","lanName":"Spanish","url":"https://sub.example/es.srt","size":"140"},` +
				`{"lan":"en","lanName":"Bad","url":"https://pacdn.aoneroom.com/other/aa348f2541d13ffe1a8ea6f9e14f3ed5.srt","size":"34"}]}}`))
		default:
			sawDummy = true
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := newClient([]string{srv.URL})
	if err != nil {
		t.Fatalf("newClient failed: %v", err)
	}

	movieResults, err := client.Search(context.Background(), "avatar", provider.ModeMovies)
	if err != nil {
		t.Fatalf("movie Search failed: %v", err)
	}
	if len(movieResults) != 1 {
		t.Fatalf("movie results = %d, want 1", len(movieResults))
	}
	movie := movieResults[0]
	if movie.ID != "1654274595068805784" || movie.MediaType != provider.MediaTypeMovie || movie.Year != "2009" {
		t.Errorf("movie result mismatch: %+v", movie)
	}
	if movie.CoverURL != "https://img.example/avatar.jpg" {
		t.Errorf("movie cover = %q", movie.CoverURL)
	}
	if len(movie.Genres) != 2 || movie.Genres[1] != "Adventure" {
		t.Errorf("movie genres = %v", movie.Genres)
	}

	tvResults, err := client.Search(context.Background(), "pati", provider.ModeTV)
	if err != nil {
		t.Fatalf("tv Search failed: %v", err)
	}
	if len(tvResults) != 1 || tvResults[0].MediaType != provider.MediaTypeTV {
		t.Fatalf("tv results mismatch: %+v", tvResults)
	}
	tv := tvResults[0]

	movieEpisodes, err := client.FetchEpisodes(context.Background(), movie)
	if err != nil {
		t.Fatalf("movie FetchEpisodes failed: %v", err)
	}
	if len(movieEpisodes) != 1 || movieEpisodes[0].ID != movie.ID {
		t.Errorf("movie episodes mismatch: %+v", movieEpisodes)
	}

	tvEpisodes, err := client.FetchEpisodes(context.Background(), tv)
	if err != nil {
		t.Fatalf("tv FetchEpisodes failed: %v", err)
	}
	if len(tvEpisodes) != 4 {
		t.Fatalf("tv episodes = %d, want 4: %+v", len(tvEpisodes), tvEpisodes)
	}
	if tvEpisodes[2].Season != 2 || tvEpisodes[2].Episode != 1 || tvEpisodes[3].Episode != 3 {
		t.Errorf("tv episode numbering mismatch: %+v", tvEpisodes)
	}

	movieSources, err := client.ResolveSource(context.Background(), movie.ID, provider.Episode{ID: movie.ID})
	if err != nil {
		t.Fatalf("movie ResolveSource failed: %v", err)
	}
	if len(movieSources) != 2 {
		t.Fatalf("movie sources = %d, want 2: %+v", len(movieSources), movieSources)
	}
	var dash *provider.MediaSource
	for i := range movieSources {
		if movieSources[i].Type == sourceTypeDASH {
			dash = &movieSources[i]
		}
		if movieSources[i].Quality != "480p" || movieSources[i].Height != 480 {
			t.Errorf("source quality mismatch: %+v", movieSources[i])
		}
	}
	if dash == nil {
		t.Fatalf("missing DASH source: %+v", movieSources)
	}
	if dash.CookieHeader != "Edge-Cache-Cookie=urlprefix=abc:sign=def:t=1" {
		t.Errorf("DASH cookie = %q", dash.CookieHeader)
	}
	if len(dash.ExtraArgs) != 2 || dash.ExtraArgs[1] != "--demuxer-lavf-format=dash" {
		t.Errorf("DASH extra args = %v", dash.ExtraArgs)
	}
	if len(dash.Subtitles) != 2 || dash.Subtitles[0].Language != "en" || dash.Subtitles[1].Language != "es" {
		t.Errorf("subtitles mismatch: %+v", dash.Subtitles)
	}
	for _, src := range movieSources {
		if strings.Contains(src.URL, "macdn.aoneroom.com") {
			t.Errorf("dummy stream was not filtered: %s", src.URL)
		}
	}

	if _, err := client.ResolveSource(context.Background(), tv.ID, provider.Episode{ID: tv.ID, Season: 1, Episode: 1}); err != nil {
		t.Fatalf("tv ResolveSource failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !sawBearer {
		t.Error("requests after visitor-login must carry Bearer token")
	}
	if !sawSignature {
		t.Error("requests must carry a signed x-tr-signature header")
	}
	if !sawSeasonQuery {
		t.Error("series play-info must pass se and ep")
	}
	if !sawResourceVip {
		t.Error("resource/v2 must pass isVip=true")
	}
	if sawDummy {
		t.Error("unexpected endpoint was requested")
	}
}
