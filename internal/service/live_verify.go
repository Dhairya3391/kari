package service

import (
	"context"
	"errors"
	"sync"

	"kari/internal/logging"
	"kari/internal/provider"
	"kari/internal/timeouts"
)

const (
	// liveVerifyTimeout bounds the whole verification pass for one provider
	// batch. Probes run concurrently, so this is the added playback-start
	// latency even when several mirrors are dead.
	liveVerifyTimeout = timeouts.LiveVerify
	// liveVerifyParallelism keeps a provider batch from opening dozens of
	// sockets at once while still checking mirrors in parallel.
	liveVerifyParallelism = 8
)

// verifyLiveSources probes sources through the provider's declared verifier
// and keeps the reachable rows in their original order. When no source is
// reachable, rows that failed for a definite reason (refused connection, HTTP
// error, invalid playlist) are dropped; only inconclusive rows (timeout or
// cancellation) are kept because a slow or geo-restricted probe is not proof
// of death. When no row is even inconclusive the batch is dropped so the
// service can try another provider or report the channel as unavailable.
// Providers without the capability pass through untouched.
func verifyLiveSources(ctx context.Context, mode provider.ContentType, verifier provider.LiveStreamVerifier, sources []provider.MediaSource) []provider.MediaSource {
	if len(sources) == 0 {
		return sources
	}
	ctx, cancel := context.WithTimeout(ctx, liveVerifyTimeout)
	defer cancel()

	// Each goroutine writes only its own slot, so the slices need no lock.
	reachable := make([]bool, len(sources))
	unproven := make([]bool, len(sources))
	var wg sync.WaitGroup
	sem := make(chan struct{}, liveVerifyParallelism)
	for i := range sources {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				unproven[i] = true
				return
			}
			defer func() { <-sem }()
			if err := verifier.VerifyLiveStream(ctx, mode, sources[i]); err != nil {
				if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
					unproven[i] = true
				}
				mediaLog.Debug("live source failed verification", "url", logging.Redact(sources[i].URL), "err", err)
				return
			}
			reachable[i] = true
		}()
	}
	wg.Wait()

	verified := make([]provider.MediaSource, 0, len(sources))
	for i, ok := range reachable {
		if ok {
			verified = append(verified, sources[i])
		}
	}
	if len(verified) > 0 {
		if dropped := len(sources) - len(verified); dropped > 0 {
			mediaLog.Debug("dropped unreachable live sources", "kept", len(verified), "dropped", dropped)
		}
		return verified
	}

	var inconclusive []provider.MediaSource
	for i, ok := range unproven {
		if ok {
			inconclusive = append(inconclusive, sources[i])
		}
	}
	if len(inconclusive) > 0 {
		mediaLog.Debug("live verification inconclusive; keeping unproven rows", "kept", len(inconclusive), "dropped", len(sources)-len(inconclusive))
		return inconclusive
	}
	mediaLog.Debug("no live source passed verification; dropping batch", "sources", len(sources))
	return nil
}
