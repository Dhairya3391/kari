package tui

import (
	"context"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"kari/internal/downloader"
	"kari/internal/model"
	"kari/internal/provider"
	"kari/internal/service"
)

type captureDownloader struct {
	mu       sync.Mutex
	requests []downloader.DownloadRequest
}

func (c *captureDownloader) Download(_ context.Context, req downloader.DownloadRequest) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, req)
	return nil
}

func (c *captureDownloader) CleanupPartial(string, string, ...string) {}

func TestDownloadCmdUsesPickerAudioOrderForManifestSource(t *testing.T) {
	dl := &captureDownloader{}
	svc := service.NewDownloadService(t.TempDir(), dl, nil, nil)

	m := rankingTestModel()
	m.appCtx = context.Background()
	m.downloadChan = make(chan tea.Msg, 4)
	m.downloadService = svc
	m.appMode = provider.ModeMovies
	m.registry = &provider.Registry{}
	m.registry.Register(&langProviderFake{
		fakeProviderForSwitch: fakeProviderForSwitch{name: "p", modes: []provider.Mode{{Name: provider.ModeMovies}}},
		langs: []provider.AudioLanguage{
			{Code: "hi", Display: "Hindi"},
			{Code: "en", Display: "English"},
		},
	})

	source := provider.MediaSource{
		URL:            "https://cdn.example/variant.m3u8",
		ManifestURL:    "https://cdn.example/master.m3u8",
		Type:           provider.SourceTypeHLS,
		Height:         720,
		PreferredAudio: "en",
		Audio:          provider.AudioInfo{Languages: []string{"en", "hi"}},
		AudioTracks: []provider.AudioTrackRef{
			{URL: "https://cdn.example/en.m3u8", Code: "en"},
			{URL: "https://cdn.example/hi.m3u8", Code: "hi"},
		},
	}
	resolved := model.ResolvedMedia{
		SeriesTitle:  "T",
		EpisodeTitle: "E1",
		Playback:     []provider.MediaSource{source},
	}
	cmd := m.downloadCmd(1, resolved)
	_ = cmd()
	select {
	case msg := <-m.downloadChan:
		done, ok := msg.(downloadDoneMsg)
		if !ok {
			t.Fatalf("unexpected message %T", msg)
		}
		if done.err != nil {
			t.Fatalf("download error: %v", done.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("download did not finish")
	}

	dl.mu.Lock()
	requests := append([]downloader.DownloadRequest(nil), dl.requests...)
	dl.mu.Unlock()
	if len(requests) != 1 || len(requests[0].Sources) != 1 {
		t.Fatalf("requests = %+v, want one source", requests)
	}
	if got := requests[0].Sources[0].PreferredAudio; got != "hi" {
		t.Fatalf("PreferredAudio = %q, want picker-first hi", got)
	}
	if resolved.Playback[0].PreferredAudio != "en" {
		t.Fatalf("caller playback mutated to %q, want unchanged en", resolved.Playback[0].PreferredAudio)
	}
}
