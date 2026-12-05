package service

import (
	"context"
	"testing"

	"kari/internal/provider"
)

// Anime sub downloads keep the original audio even when its language is
// switched off in the picker.
func TestBatchDownloadAnimeSubIgnoresDisabledLanguage(t *testing.T) {
	sub := &resolveStub{name: "miruro", mode: provider.ModeAnime,
		sources: []provider.MediaSource{{URL: "https://cdn.example.com/sub.m3u8", Quality: "1080p", Language: "ja"}}}
	svc := NewDownloadService(t.TempDir(), &fakeDownloader{}, NewMediaService(newTestRegistry(sub)), nil)
	series := provider.SearchResult{Title: "T", ID: "1", Provider: "miruro", MediaType: provider.MediaTypeTV}
	episodes := []provider.Episode{{Title: "E1", Episode: 1, Audio: provider.AudioSub}}
	results := svc.BatchDownload(context.Background(), series, episodes, provider.ModeAnime, 0,
		map[string]bool{"ja": false}, nil)
	if len(results) != 1 {
		t.Fatalf("results = %+v, want one", results)
	}
	if results[0].Err != nil {
		t.Fatalf("sub download failed: %v", results[0].Err)
	}
}

// Dub downloads must still drop a source whose language is switched off.
func TestBatchDownloadAnimeDubKeepsLanguageFilter(t *testing.T) {
	dub := &resolveStub{name: "miruro", mode: provider.ModeAnime,
		sources: []provider.MediaSource{{URL: "https://cdn.example.com/dub.m3u8", Quality: "1080p", Language: "ja"}}}
	svc := NewDownloadService(t.TempDir(), &fakeDownloader{}, NewMediaService(newTestRegistry(dub)), nil)
	series := provider.SearchResult{Title: "T", ID: "1", Provider: "miruro", MediaType: provider.MediaTypeTV}
	episodes := []provider.Episode{{Title: "E1", Episode: 1, Audio: provider.AudioDub}}
	results := svc.BatchDownload(context.Background(), series, episodes, provider.ModeAnime, 0,
		map[string]bool{"ja": false}, nil)
	if len(results) != 1 || results[0].Err == nil {
		t.Fatalf("dub download must keep the language filter, got %+v", results)
	}
}
