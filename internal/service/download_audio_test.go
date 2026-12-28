package service

import (
	"context"
	"testing"

	"kari/internal/provider"
)

func TestBatchDownloadUsesPickerAudioOrderForManifestSource(t *testing.T) {
	src := provider.MediaSource{
		URL:            "https://cdn.example/variant720.m3u8",
		ManifestURL:    "https://cdn.example/master.m3u8",
		Quality:        "720p",
		Height:         720,
		PreferredAudio: "en",
		Audio:          provider.AudioInfo{Languages: []string{"en", "hi"}},
		AudioTracks: []provider.AudioTrackRef{
			{URL: "https://cdn.example/en.m3u8", Code: "en"},
			{URL: "https://cdn.example/hi.m3u8", Code: "hi"},
		},
	}
	stub := &resolveStub{name: "vega", mode: provider.ModeMovies, sources: []provider.MediaSource{src}}
	dl := &fakeDownloader{}
	svc := NewDownloadService(t.TempDir(), dl, NewMediaService(newTestRegistry(stub)), nil)
	series := provider.SearchResult{Title: "T", ID: "1", Provider: "vega", TMDBID: 42, MediaType: provider.MediaTypeMovie}
	episodes := []provider.Episode{{Title: "E1", TMDBID: 42}}
	results := svc.BatchDownloadWithActiveAndAudioOrder(context.Background(), series, episodes,
		provider.ModeMovies, 0, map[string]bool{"en": true, "hi": true}, []string{"hi", "en"}, "", nil, nil)
	if len(results) != 1 || results[0].Err != nil {
		t.Fatalf("results = %+v, want one successful episode", results)
	}
	if len(dl.requests) != 1 || len(dl.requests[0].Sources) != 1 {
		t.Fatalf("requests = %+v, want one source", dl.requests)
	}
	if got := dl.requests[0].Sources[0].PreferredAudio; got != "hi" {
		t.Fatalf("PreferredAudio = %q, want picker-first hi", got)
	}
}

func TestBatchDownloadAnimeSubSetsOriginalPreferredAudio(t *testing.T) {
	src := provider.MediaSource{
		URL:            "https://cdn.example/variant.m3u8",
		ManifestURL:    "https://cdn.example/master.m3u8",
		Quality:        "1080p",
		Height:         1080,
		Language:       "ja",
		PreferredAudio: "en",
		Audio:          provider.AudioInfo{Languages: []string{"en", "ja"}},
	}
	stub := &resolveStub{name: "miruro", mode: provider.ModeAnime, sources: []provider.MediaSource{src}}
	dl := &fakeDownloader{}
	svc := NewDownloadService(t.TempDir(), dl, NewMediaService(newTestRegistry(stub)), nil)
	series := provider.SearchResult{Title: "T", ID: "1", Provider: "miruro", MediaType: provider.MediaTypeTV}
	episodes := []provider.Episode{{Title: "E1", Episode: 1, Audio: provider.AudioSub}}
	results := svc.BatchDownload(context.Background(), series, episodes, provider.ModeAnime, 0,
		map[string]bool{"en": true, "ja": false}, nil)
	if len(results) != 1 || results[0].Err != nil {
		t.Fatalf("results = %+v, want one successful episode", results)
	}
	if len(dl.requests) != 1 || len(dl.requests[0].Sources) != 1 {
		t.Fatalf("requests = %+v, want one source", dl.requests)
	}
	if got := dl.requests[0].Sources[0].PreferredAudio; got != "ja" {
		t.Fatalf("PreferredAudio = %q, want original ja", got)
	}
}

func TestBatchDownloadPreferredAudioFallsBackToEnabledOrder(t *testing.T) {
	src := provider.MediaSource{
		URL:         "https://cdn.example/variant.m3u8",
		ManifestURL: "https://cdn.example/master.m3u8",
		Quality:     "720p",
		Height:      720,
		Audio:       provider.AudioInfo{Languages: []string{"hi", "en"}},
	}
	stub := &resolveStub{name: "vega", mode: provider.ModeMovies, sources: []provider.MediaSource{src}}
	dl := &fakeDownloader{}
	svc := NewDownloadService(t.TempDir(), dl, NewMediaService(newTestRegistry(stub)), nil)
	series := provider.SearchResult{Title: "T", ID: "1", Provider: "vega", TMDBID: 42, MediaType: provider.MediaTypeMovie}
	episodes := []provider.Episode{{Title: "E1", TMDBID: 42}}
	results := svc.BatchDownload(context.Background(), series, episodes, provider.ModeMovies, 0,
		map[string]bool{"en": true, "hi": true}, nil)
	if len(results) != 1 || results[0].Err != nil {
		t.Fatalf("results = %+v, want one successful episode", results)
	}
	if len(dl.requests) != 1 || len(dl.requests[0].Sources) != 1 {
		t.Fatalf("requests = %+v, want one source", dl.requests)
	}
	if got := dl.requests[0].Sources[0].PreferredAudio; got != "en" {
		t.Fatalf("PreferredAudio = %q, want deterministic enabled-order en", got)
	}
}
