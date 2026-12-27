package service

import (
	"context"
	"errors"
	"sync"
	"testing"

	"kari/internal/provider"
)

// fakeLiveProvider is a minimal live provider that reports one result per
// search and exposes per-result lanes and verification behavior.
type fakeLiveProvider struct {
	name    string
	results []provider.SearchResult
	lanes   map[string][]provider.MediaSource
	verify  func(provider.MediaSource) error
	mu      sync.Mutex
	probes  []string
}

func (f *fakeLiveProvider) Name() string { return f.name }
func (f *fakeLiveProvider) Modes() []provider.Mode {
	return []provider.Mode{{Name: provider.ModeLive}}
}
func (f *fakeLiveProvider) Search(context.Context, string, provider.ContentType) ([]provider.SearchResult, error) {
	return f.results, nil
}

func (f *fakeLiveProvider) FetchEpisodes(_ context.Context, series provider.SearchResult) ([]provider.Episode, error) {
	return []provider.Episode{{Title: series.Title, ID: series.ID}}, nil
}

func (f *fakeLiveProvider) ResolveSource(_ context.Context, mediaID string, _ provider.Episode) ([]provider.MediaSource, error) {
	if lanes := f.lanes[mediaID]; len(lanes) > 0 {
		return lanes, nil
	}
	return nil, provider.ErrNoSources
}

func (f *fakeLiveProvider) VerifyLiveStream(_ context.Context, _ provider.ContentType, source provider.MediaSource) error {
	f.mu.Lock()
	f.probes = append(f.probes, source.URL)
	f.mu.Unlock()
	if f.verify != nil {
		return f.verify(source)
	}
	return nil
}

func (f *fakeLiveProvider) probeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.probes)
}

func TestFilterAvailableLiveHidesDeadResults(t *testing.T) {
	lanes := map[string][]provider.MediaSource{
		"one":   {{URL: "https://ok.example/live.m3u8"}, {URL: "https://dead.example/live.m3u8"}},
		"two":   {{URL: "https://dead.example/live.m3u8"}},
		"three": {{URL: "https://dead.example/live.m3u8"}},
	}
	p := &fakeLiveProvider{
		name: "fakelive",
		results: []provider.SearchResult{
			{ID: "one", Title: "One", Provider: "fakelive"},
			{ID: "two", Title: "Two", Provider: "fakelive"},
			{ID: "three", Title: "Three", Provider: "fakelive"},
		},
		lanes: lanes,
		verify: func(source provider.MediaSource) error {
			if source.URL == "https://dead.example/live.m3u8" {
				return errors.New("HTTP 403")
			}
			return nil
		},
	}
	svc := NewMediaService(newTestRegistry(p))

	kept := svc.FilterAvailableLive(context.Background(), p.results)
	if len(kept) != 1 || kept[0].ID != "one" {
		t.Fatalf("kept = %+v, want only result one", kept)
	}

	// A second pass is served from the availability cache without new probes.
	probes := p.probeCount()
	kept = svc.FilterAvailableLive(context.Background(), p.results)
	if len(kept) != 1 || kept[0].ID != "one" {
		t.Fatalf("cached kept = %+v, want only result one", kept)
	}
	if p.probeCount() != probes {
		t.Errorf("second pass probed again: %d -> %d", probes, p.probeCount())
	}
}

func TestFilterAvailableLiveHidesTimeoutsAndEmptyLanes(t *testing.T) {
	p := &fakeLiveProvider{
		name: "fakelive",
		results: []provider.SearchResult{
			{ID: "slow", Title: "Slow", Provider: "fakelive"},
			{ID: "empty", Title: "Empty", Provider: "fakelive"},
		},
		lanes: map[string][]provider.MediaSource{
			"slow": {{URL: "https://slow.example/live.m3u8"}},
		},
		verify: func(provider.MediaSource) error {
			return context.DeadlineExceeded
		},
	}
	svc := NewMediaService(newTestRegistry(p))

	kept := svc.FilterAvailableLive(context.Background(), p.results)
	if len(kept) != 0 {
		t.Fatalf("kept = %+v, want none (timeout and missing lanes are not playable)", kept)
	}
}

func TestFilterAvailableLiveKeepsProvidersWithoutVerifier(t *testing.T) {
	results := []provider.SearchResult{{ID: "x", Title: "X", Provider: "plain"}}
	svc := NewMediaService(newTestRegistry())

	kept := svc.FilterAvailableLive(context.Background(), results)
	if len(kept) != 1 || kept[0].ID != "x" {
		t.Fatalf("kept = %+v, want the row untouched", kept)
	}
}
