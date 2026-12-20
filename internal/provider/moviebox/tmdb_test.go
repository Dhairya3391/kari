package moviebox

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"kari/internal/provider"
	"kari/internal/tmdb"
)

func TestMovieBoxResolvesTMDBIDForPlayback(t *testing.T) {
	var mu sync.Mutex
	var keywords []string
	tmdbHits := 0
	playInfoSubject := ""

	mbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case endpointVisitorLogin:
			_, _ = w.Write([]byte(`{"code":0,"data":{"token":"guest"}}`))
		case endpointSearch:
			var body searchRequest
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			keywords = append(keywords, body.Keyword)
			mu.Unlock()
			if body.Keyword != "Ultimate Spider-Man" {
				_, _ = w.Write([]byte(`{"code":0,"data":{"results":[]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"results":[{"subjects":[` +
				`{"subjectId":"111","subjectType":2,"title":"Ultimate Spider-Man [Hindi] S1-S3","releaseDate":"2017-01-01"},` +
				`{"subjectId":"3841810757650367824","subjectType":2,"title":"Ultimate Spider-Man S1-S4","releaseDate":"2012-04-01"}` +
				`]}]}}`))
		case endpointPlayInfoV2:
			mu.Lock()
			playInfoSubject = r.URL.Query().Get("subjectId")
			mu.Unlock()
			if playInfoSubject != "3841810757650367824" {
				_, _ = w.Write([]byte(`{"code":0,"data":{"streams":[]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"streams":[` +
				`{"id":"s1","url":"https://cdn.example/ep1.m3u8","format":"hls","resolutions":"1280x720"}` +
				`]}}`))
		case endpointPlayInfo:
			_, _ = w.Write([]byte(`{"code":0,"data":{"streamList":[]}}`))
		case endpointResourceV2:
			_, _ = w.Write([]byte(`{"code":0,"data":{"list":[]}}`))
		case endpointExtCaptions:
			_, _ = w.Write([]byte(`{"code":0,"data":{"extCaptions":[]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mbSrv.Close()

	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tv/34391" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("api_key") == "" {
			http.Error(w, "missing key", http.StatusUnauthorized)
			return
		}
		mu.Lock()
		tmdbHits++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"Marvel's Ultimate Spider-Man","first_air_date":"2012-04-01",` +
			`"alternative_titles":{"results":[{"title":"Ultimate Spiderman"}]}}`))
	}))
	defer tmdbSrv.Close()

	client, err := newClient([]string{mbSrv.URL})
	if err != nil {
		t.Fatalf("newClient failed: %v", err)
	}
	client.keyPool = tmdb.NewKeyPool([]string{"test-key"})
	client.tmdbBase = tmdbSrv.URL

	sources, err := client.ResolveSource(context.Background(), "34391", provider.Episode{Season: 1, Episode: 1})
	if err != nil {
		t.Fatalf("ResolveSource = %v", err)
	}
	if len(sources) != 1 || sources[0].URL != "https://cdn.example/ep1.m3u8" {
		t.Fatalf("sources = %+v, want one resolved stream", sources)
	}
	mu.Lock()
	if tmdbHits != 1 {
		t.Errorf("tmdb hits = %d, want 1", tmdbHits)
	}
	if len(keywords) != 2 || keywords[0] != "Marvel's Ultimate Spider-Man" || keywords[1] != "Ultimate Spider-Man" {
		t.Errorf("search keywords = %v, want full title then prefix-stripped title", keywords)
	}
	if playInfoSubject != "3841810757650367824" {
		t.Errorf("play-info subjectId = %q, want matched MovieBox subject id", playInfoSubject)
	}
	mu.Unlock()

	if _, err := client.ResolveSource(context.Background(), "34391", provider.Episode{Season: 1, Episode: 2}); err != nil {
		t.Fatalf("second ResolveSource = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if tmdbHits != 1 {
		t.Errorf("tmdb hits after cached resolve = %d, want 1", tmdbHits)
	}
	if len(keywords) != 2 {
		t.Errorf("search keywords after cached resolve = %v, want cache reuse", keywords)
	}
}

func TestMovieBoxPickMatchPrefersYearAndEnglishTitle(t *testing.T) {
	results := []provider.SearchResult{
		{ID: "hindi", Title: "Ultimate Spider-Man [Hindi] S1-S3", Year: "2017"},
		{ID: "english", Title: "Ultimate Spider-Man S1-S4", Year: "2012"},
	}
	got, ok := pickMovieBoxMatch("Marvel's Ultimate Spider-Man", "2012", results)
	if !ok || got != "english" {
		t.Fatalf("pickMovieBoxMatch = %q, %v; want english/true", got, ok)
	}
	if _, ok := pickMovieBoxMatch("Ultimate Spider-Man", "1999", results); ok {
		t.Fatal("year mismatch should not match any result")
	}
}

func TestMovieBoxPassesThroughSubjectIDs(t *testing.T) {
	client := &Client{}
	if got := client.resolveSubjectID(context.Background(), "3841810757650367824", true); got != "3841810757650367824" {
		t.Errorf("subject id = %q, want unchanged", got)
	}
}
