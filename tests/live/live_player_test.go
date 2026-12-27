//go:build live

package live

import (
	"fmt"
	"os"
	"testing"
	"time"

	"kari/internal/model"
	"kari/internal/player"
	"kari/internal/provider"
)

// TestLiveMPVPlayback drives the production player path for every live
// provider: resolve a verified live source, build the same ResolvedMedia the
// TUI builds, and run MPVPlayer through the registry. Progress is observed
// through the registry's production observer, exactly like the TUI's Rich
// Presence feed.
func TestLiveMPVPlayback(t *testing.T) {
	reg := newRegistry(t)

	for _, p := range reg.ProvidersForMode(provider.ModeLive) {
		p := p
		t.Run(p.Name(), func(t *testing.T) {
			episodeSource, ok := p.(provider.EpisodeSource)
			if !ok {
				t.Skip("provider does not support playback")
			}
			verifier, ok := p.(provider.LiveStreamVerifier)
			if !ok {
				t.Fatalf("live provider %q does not verify sources before playback", p.Name())
			}
			ctx := ctxWithTimeout(t)

			results, err := p.Search(ctx, "", provider.ModeLive)
			skipOnCatalogDrift(t, "search", err)

			verifiedAny := false
			for _, pick := range results {
				episodes, epErr := episodeSource.FetchEpisodes(ctx, pick)
				if epErr != nil {
					continue
				}
				ep := provider.Episode{}
				if len(episodes) > 0 {
					ep = episodes[0]
				}
				sources, resolveErr := episodeSource.ResolveSource(ctx, pick.ID, ep)
				if resolveErr != nil {
					continue
				}
				sources = provider.FilterDirectSources(sources)
				verified := make([]provider.MediaSource, 0, len(sources))
				for _, src := range sources {
					if verifier.VerifyLiveStream(ctx, provider.ModeLive, src) == nil {
						verified = append(verified, src)
					}
				}
				if len(verified) == 0 {
					continue
				}
				verifiedAny = true
				if err := playLiveSources(t, verified, pick.Title); err == nil {
					return
				} else {
					t.Logf("MPV rejected the verified sources for %q: %v", pick.Title, err)
				}
			}
			if !verifiedAny {
				t.Skip("no verified source in the sampled catalog")
			}
			t.Fatal("MPV rejected every verified direct source in the live catalog")
		})
	}
}

// playLiveSources runs the production MPV player and waits for playback
// evidence. Passing verified mirrors together lets MPV try its normal fallback
// order when a reachable URL still fails at demux time.
func playLiveSources(t *testing.T, sources []provider.MediaSource, title string) error {
	t.Helper()
	resolved := model.ResolvedMedia{
		SeriesTitle: title,
		MediaType:   provider.MediaTypeLive,
		ContentMode: provider.ModeLive,
		Playback:    sources,
	}
	_ = os.Remove(player.DefaultMPVSocketPath())

	players := player.NewRegistry("mpv", player.SkipClients{}, player.SkipSettings{Provider: "off"})
	progress := make(chan player.PlaybackProgress, 8)
	players.SetProgressObserver(func(p player.PlaybackProgress) {
		select {
		case progress <- p:
		default:
		}
	})

	done := make(chan error, 1)
	go func() {
		_, err := players.PlayWithSources(resolved.Playback, resolved, "mpv")
		done <- err
	}()

	deadline := time.After(40 * time.Second)
	for {
		select {
		case p := <-progress:
			if p.PositionSecs > 1 || p.DurationSecs > 0 {
				t.Logf("production player confirmed playback pos=%.1fs dur=%.1fs", p.PositionSecs, p.DurationSecs)
				select {
				case err := <-done:
					if err != nil {
						return fmt.Errorf("player exited after playback evidence: %w", err)
					}
					return nil
				default:
				}
				quitMPV(t)
				select {
				case err := <-done:
					if err != nil {
						return fmt.Errorf("player quit after playback evidence: %w", err)
					}
				case <-time.After(15 * time.Second):
					return fmt.Errorf("player did not return within 15s of quit")
				}
				return nil
			}
		case err := <-done:
			return fmt.Errorf("player returned without playback: %w", err)
		case <-deadline:
			quitMPV(t)
			select {
			case err := <-done:
				return fmt.Errorf("no playback progress within 40s; player returned: %v", err)
			case <-time.After(15 * time.Second):
				return fmt.Errorf("no playback progress within 40s; player did not exit after quit")
			}
		}
	}
}
