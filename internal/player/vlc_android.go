//go:build android

package player

import (
	"fmt"
	"os"
	"path/filepath"

	"kari/internal/model"
	"kari/internal/provider"
)

// VLCPlayer launches VLC on Android via intent.
type VLCPlayer struct {
	launcher *androidLauncher
}

var _ Player = (*VLCPlayer)(nil)

// Name implements Player.
func (p *VLCPlayer) Name() string {
	return "vlc"
}

// Available implements Player.
func (p *VLCPlayer) Available() bool {
	return isPackageAvailable(vlcAndroidPackageName())
}

// Play implements Player.
func (p *VLCPlayer) Play(sources []provider.MediaSource, media model.ResolvedMedia) (PlaybackResult, error) {
	return playWithVLCAndroid(sources, media, p.launcher)
}

func playWithVLCAndroid(
	sources []provider.MediaSource,
	media model.ResolvedMedia,
	launcher *androidLauncher,
) (PlaybackResult, error) {
	return attemptSources("vlc", media.DisplayTitle(), sources, func(source provider.MediaSource) (PlaybackResult, error) {
		if err := playSingleSourceWithVLCAndroid(source, media, launcher); err != nil {
			return PlaybackResult{}, err
		}
		return PlaybackResult{}, &NeedsCompletionConfirmError{}
	})
}

func playSingleSourceWithVLCAndroid(
	source provider.MediaSource,
	media model.ResolvedMedia,
	launcher *androidLauncher,
) error {
	args, err := buildVLCAndroidIntent(source, media)
	if err != nil {
		return err
	}
	if err := launcher.run(args); err != nil {
		return fmt.Errorf("vlc %w", err)
	}
	return nil
}

func buildVLCAndroidIntent(
	source provider.MediaSource,
	media model.ResolvedMedia,
) ([]string, error) {
	args := []string{
		"start",
		"-n", vlcAndroidPackageName() + "/org.videolan.vlc.gui.video.VideoPlayerActivity",
		"-a", "android.intent.action.VIEW",
		"-t", "video/*",
		"-d", intentDataURI(source.URL),
	}

	if title := sanitizeMediaTitle(media.DisplayTitle()); title != "" {
		args = append(args, "--es", "title", title)
	}

	if subtitlePath := media.SubtitlePath(); subtitlePath != "" {
		if err := os.MkdirAll(sharedSubtitleDir, 0o700); err != nil {
			return nil, fmt.Errorf("create shared subtitle dir: %w", err)
		}
		ext := filepath.Ext(subtitlePath)
		if ext == "" {
			ext = ".srt"
		}
		target := filepath.Join(sharedSubtitleDir, "vlc-subtitle"+ext)
		if err := copyFile(subtitlePath, target); err != nil {
			return nil, fmt.Errorf("copy subtitle for vlc: %w", err)
		}
		args = append(args, "--es", "subtitles_location", target)
	}

	if media.StartTime > 5 {
		args = append(args, "--ez", "from_start", "false")
		args = append(args, "--ei", "position", fmt.Sprintf("%d", int(media.StartTime*1000)))
	}

	return args, nil
}
