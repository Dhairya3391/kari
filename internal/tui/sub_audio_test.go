package tui

import (
	"testing"

	"kari/internal/filter"
	"kari/internal/model"
	"kari/internal/provider"
)

// A disabled Japanese language must not remove the anime sub source from the
// preview list, because sub mode always plays its original audio.
func TestAnimeSubRankingIgnoresDisabledLanguage(t *testing.T) {
	m := rankingTestModel()
	m.appMode = provider.ModeAnime
	m.audioMode = provider.AudioSub
	m.filterScope = filter.FromLegacy(qualityAll, 0, map[string]bool{"ja": false}, "", "", false, "")
	m.resolved = &model.ResolvedMedia{Playback: []provider.MediaSource{
		{URL: "https://cdn.example.com/sub.m3u8", Quality: "1080p", Resolver: "miruro", Language: "ja"},
	}}
	m.rankAndSelectSources()
	if len(m.rankedSources) != 1 {
		t.Fatalf("ranked = %d rows, want the Japanese sub source", len(m.rankedSources))
	}
}

// Playback in sub mode starts on the stream's declared language, or Japanese
// when the provider left the lane untagged, even if Japanese is switched off.
func TestPlayCmdAnimeSubStartsOnOriginalAudio(t *testing.T) {
	m := readySourceModel()
	m.appMode = provider.ModeAnime
	m.audioMode = provider.AudioSub
	m.rankedSources = nil
	m.resolved.Playback = []provider.MediaSource{
		{URL: "https://cdn.example.com/sub.m3u8", Quality: "1080p", Resolver: "miruro", Language: "ja"},
		{URL: "https://cdn.example.com/untagged.m3u8", Quality: "1080p", Resolver: "other"},
	}
	m.filterScope = filter.FromLegacy(qualityAll, 0, map[string]bool{"ja": false}, "", "", false, "")
	_ = m.playCmdWithStartTime(7, 0)
	for i, want := range []string{"ja", "ja"} {
		if got := m.resolved.Playback[i].PreferredAudio; got != want {
			t.Errorf("source %d PreferredAudio = %q, want %q", i, got, want)
		}
	}
}

// Selecting the Dual track must keep the language filter instead of forcing
// the original audio, even though the legacy audio mode reads "sub".
func TestAnimeDualTrackKeepsLanguagePreference(t *testing.T) {
	m := rankingTestModel()
	m.appMode = provider.ModeAnime
	m.filterScope = filter.FromLegacy(qualityAll, 0, map[string]bool{"ja": false}, "", "", false, "")
	m.setAudioTrack(provider.TrackDual)
	m.resolved = &model.ResolvedMedia{Playback: []provider.MediaSource{
		{URL: "https://cdn.example.com/sub.m3u8", Quality: "1080p", Resolver: "miruro", Language: "ja"},
	}}
	m.rankAndSelectSources()
	if len(m.rankedSources) != 0 {
		t.Fatalf("Dual track must keep the language filter, got %d rows", len(m.rankedSources))
	}
}

func TestPlayCmdAnimeDualDoesNotForceOriginalAudio(t *testing.T) {
	m := readySourceModel()
	m.appMode = provider.ModeAnime
	m.rankedSources = nil
	m.filterScope = filter.FromLegacy(qualityAll, 0, map[string]bool{"ja": false}, "", "", false, "")
	m.setAudioTrack(provider.TrackDual)
	m.resolved.Playback = []provider.MediaSource{
		{URL: "https://cdn.example.com/sub.m3u8", Quality: "1080p", Resolver: "miruro", Language: "ja"},
	}
	_ = m.playCmdWithStartTime(7, 0)
	if got := m.resolved.Playback[0].PreferredAudio; got == "ja" {
		t.Error("Dual track must not force Japanese audio")
	}
}
