//go:build !android

// Desktop launchers for external players: VLC everywhere, and IINA wherever
// its binary can be found (in practice macOS). IINA supports mpv-compatible
// IPC telemetry, while VLC reports NeedsCompletionConfirm.
package player

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"kari/internal/lang"
	"kari/internal/model"
	"kari/internal/provider"
	"kari/internal/util"
)

const vlcStartupTimeout = 3 * time.Second

// VLCPlayer launches VLC with per-source args.
type VLCPlayer struct{}

var _ Player = (*VLCPlayer)(nil)

// Name implements Player.
func (p *VLCPlayer) Name() string { return "vlc" }

// Available implements Player.
func (p *VLCPlayer) Available() bool { return vlcBinary() != "" }

// Play implements Player.
func (p *VLCPlayer) Play(sources []provider.MediaSource, media model.ResolvedMedia) (PlaybackResult, error) {
	return attemptSources("vlc", media.DisplayTitle(), sources, func(source provider.MediaSource) (PlaybackResult, error) {
		if err := playSingleSourceWithVLC(source, media); err != nil {
			return PlaybackResult{}, err
		}
		return PlaybackResult{}, &NeedsCompletionConfirmError{}
	})
}

// vlcBinary locates VLC across PATH and the standard macOS app bundle,
// which is never on PATH after a drag-install.
func vlcBinary() string {
	if path, err := exec.LookPath("vlc"); err == nil {
		return path
	}
	path := "/Applications/VLC.app/Contents/MacOS/VLC"
	if _, err := os.Stat(path); err == nil {
		return path
	}
	return ""
}

// playSingleSourceWithVLC starts VLC and treats a launch that survives the
// startup window as success; VLC gives no usable exit semantics for streams.
func playSingleSourceWithVLC(source provider.MediaSource, media model.ResolvedMedia) error {
	args := buildVLCArgs(source, media)
	playerLog.Debug("vlc launching", "args", len(args))

	cmd := exec.Command(vlcBinary(), args...)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to start vlc: %w", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	select {
	case err := <-done:
		if err == nil {
			return nil
		}
		return errors.New("vlc exited unexpectedly")
	case <-time.After(vlcStartupTimeout):
		return nil
	}
}

// buildVLCArgs maps transport identity and resume position onto VLC's
// option spellings.
func buildVLCArgs(source provider.MediaSource, media model.ResolvedMedia) []string {
	args := []string{
		"--play-and-exit",
		"--no-video-title-show",
	}

	if ua := strings.TrimSpace(source.UserAgent); ua != "" {
		args = append(args, "--http-user-agent="+ua)
	}
	if strings.TrimSpace(source.Referer) != "" {
		args = append(args, "--http-referrer="+source.Referer)
	}
	if strings.TrimSpace(source.CookieHeader) != "" {
		args = append(args, "--http-set-cookie="+strings.TrimSpace(source.CookieHeader))
	}
	// VLC exposes only referer/UA/cookie item options; it has no CLI flag for
	// arbitrary request headers, so addon-specific ExtraHeaders cannot be
	// forwarded here the way mpv and IINA forward them.
	if media.StartTime > 5 {
		args = append(args, fmt.Sprintf("--start-time=%d", int(media.StartTime)))
	}
	if title := media.DisplayTitle(); title != "" {
		args = append(args, "--meta-title="+sanitizeMediaTitle(title))
	}
	if codes := audioLanguagesFor(source, media); len(codes) > 0 {
		args = append(args, "--audio-language="+strings.ToLower(strings.Join(codes, ",")))
	}
	// VLC takes one slave option with a '#' separated list; repeating the flag
	// would leave only the last rendition attached.
	slaves := make([]string, 0, len(source.AudioTracks))
	for _, track := range source.AudioTracks {
		if address := strings.TrimSpace(track.URL); address != "" {
			slaves = append(slaves, address)
		}
	}
	if len(slaves) > 0 {
		args = append(args, "--input-slave="+strings.Join(slaves, "#"))
	}
	if subtitlePath := media.SubtitlePath(); subtitlePath != "" {
		args = append(args, "--sub-file="+strings.ReplaceAll(subtitlePath, `\`, `/`))
	}

	return append(args, source.URL)
}

// IINAPlayer launches the macOS IINA player (mpv-derived), reusing the
// shared process/readiness machinery from mpv.go.
type IINAPlayer struct {
	skipClients      SkipClients
	skipSettings     SkipSettings
	skipCache        *util.BoundedCache[combinedSkipTimes]
	progressObserver ProgressObserver
}

var _ Player = (*IINAPlayer)(nil)

// Name implements Player.
func (p *IINAPlayer) Name() string { return "iina" }

// Available implements Player.
func (p *IINAPlayer) Available() bool { return iinaBinary() != "" }

func (p *IINAPlayer) setSkipSettings(s SkipSettings) {
	p.skipSettings = s
}

func (p *IINAPlayer) setProgressObserver(obs ProgressObserver) {
	p.progressObserver = obs
}

// Play implements Player.
func (p *IINAPlayer) Play(sources []provider.MediaSource, media model.ResolvedMedia) (PlaybackResult, error) {
	bin := iinaBinary()
	if bin == "" {
		return PlaybackResult{}, errors.New("iina playback failed: iina-cli not found")
	}
	var defaultSkipArgs []string
	var defaultSkipScript string
	var defaultResolved bool
	// IINA speaks mpv's IPC and loads the same skip Lua script, so it can
	// receive late skip timings through the shared live sink just like mpv.
	skipSink := newLiveSkipSink(p.skipSettings)
	skipClients := p.skipClients
	skipClients.SkipSink = skipSink
	getDefaultSkipArgs := func() ([]string, string) {
		if !defaultResolved {
			defaultSkipArgs, defaultSkipScript = getSkipArgs(
				skipClients,
				p.skipSettings,
				media,
				p.skipCache,
			)
			defaultResolved = true
		}
		return defaultSkipArgs, defaultSkipScript
	}
	defer func() {
		if defaultSkipScript != "" {
			cleanupSkipScript(defaultSkipScript)
		}
	}()

	return attemptSources("iina", media.DisplayTitle(), sources, func(source provider.MediaSource) (PlaybackResult, error) {
		skipArgs, skipPath, isMiruro := resolveSourceSkipArgs(source, p.skipSettings, media)
		if isMiruro {
			defer cleanupSkipScript(skipPath)
		} else {
			skipArgs, _ = getDefaultSkipArgs()
		}
		return playSingleSourceWithIINA(bin, source, media, skipArgs, p.progressObserver, skipSink)
	})
}

// iinaBinary locates IINA's CLI wrapper across common install shapes.
func iinaBinary() string {
	if path, err := exec.LookPath("iina-cli"); err == nil {
		return path
	}
	if path, err := exec.LookPath("iina"); err == nil {
		return path
	}
	path := "/Applications/IINA.app/Contents/MacOS/iina-cli"
	if _, err := os.Stat(path); err == nil {
		return path
	}
	return ""
}

// playSingleSourceWithIINA plays one source through the shared readiness
// check; IINA speaks mpv's IPC protocol so real stats come back.
func playSingleSourceWithIINA(binary string, source provider.MediaSource, media model.ResolvedMedia, aniskipArgs []string, observer ProgressObserver, skipSink *liveSkipSink) (PlaybackResult, error) {
	socketPath := DefaultMPVSocketPath()
	args := buildIINAArgs(source, media, socketPath, aniskipArgs)
	result := startPlayerWithStartupCheck(startupCheck{
		binary:     binary,
		args:       args,
		socketPath: socketPath,
		sourceURL:  source.URL,
		isLive:     media.IsLive(),
		observer:   observer,
		skipSink:   skipSink,
	})
	if result.succeeded() {
		return result.playback, nil
	}
	if result.shortWarning {
		return PlaybackResult{}, fmt.Errorf("source rejected: stream is a short placeholder/warning video (%.1fs <= %.0fs)", result.shortDur, ShortWarningVideoMaxDuration)
	}
	if result.mpvStderr == "" {
		return PlaybackResult{}, fmt.Errorf("process exited with code %d", result.exitCode)
	}
	return PlaybackResult{}, fmt.Errorf(
		"process exited with code %d: %s",
		result.exitCode,
		result.mpvStderr,
	)
}

// buildIINAArgs mirrors buildMPVArgs minus mpv-only options IINA rejects;
// keep both in sync when adding stream options.
func buildIINAArgs(source provider.MediaSource, media model.ResolvedMedia, socketPath string, aniskipArgs []string) []string {
	args := []string{"--no-stdin", "--keep-running", source.URL, "--"}
	args = append(args,
		"--no-ytdl",
		"--term-playing-msg="+playbackMark,
		"--network-timeout=15",
		"--cache=yes",
		"--cache-pause-initial=no",
		"--demuxer-seekable-cache=yes",
		"--demuxer-max-bytes=150M",
		"--demuxer-max-back-bytes=30M",
		"--demuxer-readahead-secs=60",
		"--stream-buffer-size=8M",
		"--hls-bitrate=max",
		"--input-ipc-server="+socketPath,
	)

	if media.StartTime > 5 {
		args = append(args, fmt.Sprintf("--start=%d", int(media.StartTime)))
	}

	if ua := strings.TrimSpace(source.UserAgent); ua != "" {
		args = append(args, "--user-agent="+ua)
	}
	if strings.TrimSpace(source.Referer) != "" {
		args = append(args, "--referrer="+source.Referer)
	}

	// Same header rules as buildMPVArgs: UA/Referer via native options only.
	var headers []string
	if strings.TrimSpace(source.Referer) != "" && !source.SuppressOrigin && explicitOrigin(source) == "" {
		if origin := originFromReferer(strings.TrimSpace(source.Referer)); origin != "" {
			headers = append(headers, "Origin: "+origin)
		}
	}
	if strings.TrimSpace(source.CookieHeader) != "" {
		headers = append(headers, "Cookie: "+source.CookieHeader)
	}
	headers = append(headers, mpvExtraHeaderFields(source)...)
	if len(headers) > 0 {
		args = append(args, "--http-header-fields="+strings.Join(headers, ","))
	}

	args = appendTitleArgs(args, media.DisplayTitle())
	args = appendIINASubtitleArgs(args, media.SubtitlePath(), media.SubtitleLanguage)
	args = appendAudioLangArgs(args, audioLanguagesFor(source, media), media.DisabledAudioLanguages)
	args = appendIINAAudioTrackArgs(args, source)
	args = append(args, aniskipArgs...)
	return append(args, iinaExtraArgs(source.ExtraArgs, media.SubtitlePath())...)
}

// appendIINAAudioTrackArgs loads every manifest audio rendition via mpv's
// canonical list option: iina-cli passes args after "--" straight to libmpv,
// which never resolves the repeated --audio-file CLI alias (iina/iina#1991).
// Repeated --audio-files-append is likewise unreliable after "--".
func appendIINAAudioTrackArgs(args []string, source provider.MediaSource) []string {
	tracks := make([]string, 0, len(source.AudioTracks))
	for _, track := range source.AudioTracks {
		if address := strings.TrimSpace(track.URL); address != "" {
			tracks = append(tracks, address)
		}
	}
	if len(tracks) == 0 {
		return args
	}
	return append(args, "--audio-files="+strings.Join(tracks, ","))
}

// appendIINASubtitleArgs side-loads subtitle inputs using mpv's canonical
// list option. iina-cli forwards everything after "--" as --mpv-* into
// libmpv, where the --sub-file CLI alias is never resolved (iina/iina#1991),
// so --sub-file silently loads nothing. Verified against IINA 1.4.4:
// --sub-files=<path> loads the track, --sub-files-append does not.
func appendIINASubtitleArgs(args []string, subtitlePath, subtitleLanguage string) []string {
	if slang := lang.SubtitleLangs(subtitleLanguage); len(slang) > 0 {
		args = append(args, "--slang="+strings.Join(slang, ","))
	}
	subtitlePath = strings.TrimSpace(subtitlePath)
	if subtitlePath == "" {
		return args
	}
	subtitlePath = strings.ReplaceAll(subtitlePath, `\`, `/`)
	playerLog.Debug("subtitle side-loaded", "player", "iina", "path", subtitlePath)
	return append(args, "--sub-files="+subtitlePath)
}

// iinaExtraArgs returns ExtraArgs safe for IINA's "--" passthrough. Because
// IINA places the URL before "--", per-file brackets cannot scope demuxer
// overrides to the video only. Strip --demuxer-lavf-format= when a subtitle
// path is present so the format override does not bleed onto the subtitle
// file open. Providers that set this option target remote HLS streams whose
// CDN serves Content-Type headers, so lavf auto-detects the format anyway.
func iinaExtraArgs(extraArgs []string, subtitlePath string) []string {
	if strings.TrimSpace(subtitlePath) == "" || !hasLavfFormatOverride(extraArgs) {
		return extraArgs
	}
	out := make([]string, 0, len(extraArgs))
	for _, a := range extraArgs {
		if !strings.HasPrefix(a, "--demuxer-lavf-format=") {
			out = append(out, a)
		}
	}
	return out
}
