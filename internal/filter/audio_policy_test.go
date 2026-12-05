package filter

import (
	"testing"

	"kari/internal/provider"
)

func TestUsesOriginalAudio(t *testing.T) {
	cases := []struct {
		mode      provider.ContentType
		audioMode string
		want      bool
	}{
		{provider.ModeAnime, provider.AudioSub, true},
		{provider.ModeAnime, "", true},
		{provider.ModeAnime, " SUB ", true},
		{provider.ModeAnime, provider.AudioDub, false},
		{provider.ModeAnime, "DUB", false},
		{provider.ModeMovies, provider.AudioSub, false},
		{provider.ModeTV, provider.AudioDub, false},
	}
	for _, tc := range cases {
		if got := UsesOriginalAudio(tc.mode, tc.audioMode); got != tc.want {
			t.Errorf("UsesOriginalAudio(%q, %q) = %v, want %v", tc.mode, tc.audioMode, got, tc.want)
		}
	}
}

func TestOriginalAudioLanguage(t *testing.T) {
	if got := OriginalAudioLanguage(provider.MediaSource{Language: "hi"}); got != "hi" {
		t.Errorf("declared language = %q, want hi", got)
	}
	if got := OriginalAudioLanguage(provider.MediaSource{}); got != "ja" {
		t.Errorf("untagged language = %q, want ja", got)
	}
	if got := OriginalAudioLanguage(provider.MediaSource{Language: "  "}); got != "ja" {
		t.Errorf("blank language = %q, want ja", got)
	}
	if got := OriginalAudioLanguage(provider.MediaSource{
		Audio: provider.AudioInfo{Languages: []string{"zh"}},
	}); got != "zh" {
		t.Errorf("single manifest language = %q, want zh", got)
	}
	if got := OriginalAudioLanguage(provider.MediaSource{
		Audio: provider.AudioInfo{Languages: []string{"en", "ja"}},
	}); got != "ja" {
		t.Errorf("multiple manifest languages = %q, want ja", got)
	}
}
