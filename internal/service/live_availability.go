package service

import (
	"context"
	"sync"
	"time"

	"kari/internal/provider"
	"kari/internal/timeouts"
)

const (
	// liveAvailabilityTTL bounds how stale a playability verdict may be
	// before the next live refresh probes the result again. Live links die
	// and recover quickly, so the cache is intentionally short.
	liveAvailabilityTTL = 2 * time.Minute
	// liveAvailabilityParallelism limits concurrent result probes so a full
	// live catalog does not open every socket at once.
	liveAvailabilityParallelism = 16
	// liveAvailabilityCacheMax bounds the per-result verdict cache.
	liveAvailabilityCacheMax = 1024
)

// liveAvailabilityEntry is the cached playability verdict for one live result.
type liveAvailabilityEntry struct {
	available bool
	checkedAt time.Time
}

// FilterAvailableLive returns the live results that still have at least one
// reachable source. Results from providers without the declared
// LiveStreamVerifier capability, or without an EpisodeSource to resolve them,
// pass through unchanged. Verdicts are cached briefly per result and probes
// for the same result are coalesced, so repeated refreshes stay cheap.
func (s *MediaService) FilterAvailableLive(ctx context.Context, results []provider.SearchResult) []provider.SearchResult {
	if len(results) == 0 || s.registry == nil {
		return results
	}
	kept := make([]bool, len(results))
	verifiers := make([]provider.Provider, len(results))
	for i := range results {
		p, ok := s.registry.ProviderByNameForMode(results[i].Provider, provider.ModeLive)
		if !ok {
			kept[i] = true
			continue
		}
		if _, ok := p.(provider.LiveStreamVerifier); !ok {
			kept[i] = true
			continue
		}
		if _, ok := p.(provider.EpisodeSource); !ok {
			kept[i] = true
			continue
		}
		key := liveAvailabilityKey(results[i])
		if entry, ok := s.liveAvailability.Get(key); ok && time.Since(entry.checkedAt) < liveAvailabilityTTL {
			kept[i] = entry.available
			continue
		}
		verifiers[i] = p
	}

	var wg sync.WaitGroup
	sem := make(chan struct{}, liveAvailabilityParallelism)
	for i := range results {
		p := verifiers[i]
		if p == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			key := "live-avail|" + liveAvailabilityKey(results[i])
			value, _, _ := s.sf.Do(key, func() (any, error) {
				if entry, ok := s.liveAvailability.Get(liveAvailabilityKey(results[i])); ok && time.Since(entry.checkedAt) < liveAvailabilityTTL {
					return entry.available, nil
				}
				available := s.liveResultAvailable(ctx, p, results[i])
				// A cancelled probe is not a verdict; do not cache it.
				if ctx.Err() == nil {
					s.liveAvailability.Set(liveAvailabilityKey(results[i]), liveAvailabilityEntry{
						available: available,
						checkedAt: time.Now(),
					})
				}
				mediaLog.Debug("live availability checked", "provider", p.Name(), "title", results[i].Title, "available", available)
				return available, nil
			})
			kept[i], _ = value.(bool)
		}()
	}
	wg.Wait()

	filtered := make([]provider.SearchResult, 0, len(results))
	for i := range results {
		if kept[i] {
			filtered = append(filtered, results[i])
		}
	}
	return filtered
}

// liveAvailabilityKey identifies one live result in the availability cache.
func liveAvailabilityKey(result provider.SearchResult) string {
	return result.Provider + "|" + result.ID
}

// liveResultAvailable reports whether at least one lane of result currently
// passes its provider's live stream verifier. A timeout counts as failure:
// only a confirmed playable lane keeps the item visible.
func (s *MediaService) liveResultAvailable(ctx context.Context, p provider.Provider, result provider.SearchResult) bool {
	verifier, ok := p.(provider.LiveStreamVerifier)
	if !ok {
		return true
	}
	episodeSource, ok := p.(provider.EpisodeSource)
	if !ok {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, timeouts.LiveVerify)
	defer cancel()

	mediaID, ok := result.ResolutionID(provider.ModeLive, p.Name())
	if !ok {
		mediaID = result.ID
	}
	episode := provider.Episode{Title: result.Title, ID: result.ID}
	if episodes, err := episodeSource.FetchEpisodes(ctx, result); err == nil && len(episodes) > 0 {
		episode = episodes[0]
	}

	updates, finished := startSourceResolution(ctx, episodeSource, mediaID, episode)
	var sources []provider.MediaSource
	for updates != nil || finished != nil {
		select {
		case batch, ok := <-updates:
			if !ok {
				updates = nil
				continue
			}
			if len(batch) > 0 {
				sources = batch
			}
		case err := <-finished:
			_ = err
			finished = nil
			if updates != nil {
				for batch := range updates {
					if len(batch) > 0 {
						sources = batch
					}
				}
			}
			updates = nil
		case <-ctx.Done():
			return false
		}
	}
	if len(sources) == 0 {
		return false
	}
	return anyLiveSourceReachable(ctx, provider.ModeLive, verifier, sources)
}

// anyLiveSourceReachable reports whether any source passes the verifier.
// Unlike verifyLiveSources it keeps no inconclusive rows, because the caller
// uses the answer to decide whether to hide a live item.
func anyLiveSourceReachable(ctx context.Context, mode provider.ContentType, verifier provider.LiveStreamVerifier, sources []provider.MediaSource) bool {
	if len(sources) == 0 {
		return false
	}
	probeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	verdicts := make(chan bool, len(sources))
	for _, source := range sources {
		go func() {
			verdicts <- verifier.VerifyLiveStream(probeCtx, mode, source) == nil
		}()
	}
	for range sources {
		if <-verdicts {
			cancel()
			return true
		}
	}
	return false
}
