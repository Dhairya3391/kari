package downloader

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"kari/internal/lang"
	"kari/internal/logging"
	"kari/internal/provider"
)

// log scopes every line from this package.
var ytdlpLog = logging.With("component", "downloader.ytdlp")

// DownloadProgress is a snapshot reported during an active download.
type DownloadProgress struct {
	Percent    float64 // 0.0 to 1.0
	TotalSize  string  // e.g. "1.35GiB"
	Speed      string  // e.g. "3.47MiB/s"
	Downloaded string  // e.g. "612MiB"
	ETA        string  // e.g. "00:36"
}

// DownloadRequest describes one download job: ordered fallback sources,
// display title, destination, and the progress sink.
type DownloadRequest struct {
	Sources   []provider.MediaSource
	Title     string
	OutputDir string
	// TempDir is the directory where intermediate fragments and control
	// files are stored during download. If empty, defaults to
	// filepath.Join(OutputDir, ".tmp").
	TempDir  string
	Progress func(p DownloadProgress)
	Verify   bool
}

// Downloader is the engine contract for fetching media to disk.
// CleanupPartial removes incomplete artifacts after a failed/cancelled run.
type Downloader interface {
	Download(ctx context.Context, req DownloadRequest) error
	CleanupPartial(outputDir, title string, tempDirs ...string)
}

var knownMediaExts = map[string]struct{}{
	".mp4":  {},
	".mkv":  {},
	".webm": {},
	".m4v":  {},
	".mov":  {},
	".avi":  {},
	".ts":   {},
}

var progressRe = regexp.MustCompile(`^KARI_PROGRESS:\s*(\d+(?:\.\d+)?)%$`)

var extendedProgressRe = regexp.MustCompile(
	`^KARI_PROGRESS:\s*(\S+?)\|\s*FRAG:\s*(\S+?)\|\s*TOTAL:\s*(.*?)\|\s*TOTAL_EST:\s*(.+?)\|\s*SPEED:\s*(.+?)\|\s*ETA:\s*(.+?)\|\s*DOWNLOADED:\s*(.+)$`,
)

// errVerificationUnavailable marks an integrity check that could not reach a
// verdict (timeout, missing decoder, unsupported container). Download keeps
// the file in that case: treating an inconclusive check as corruption would
// delete a valid download and start the same source over again.
var errVerificationUnavailable = errors.New("verification unavailable")

// errVerificationFileMissing marks a successful download whose output could
// not be located. Retrying another source cannot fix a path/naming problem, so
// Download aborts instead of looping through the remaining sources.
var errVerificationFileMissing = errors.New("verification file missing")

// verifyVerdict is the outcome of inspecting ffmpeg's stderr.
type verifyVerdict int

const (
	// verifyPassed means the output contains no corruption signal.
	verifyPassed verifyVerdict = iota
	// verifyCorrupt means the output names a definite integrity failure.
	verifyCorrupt
	// verifyUnavailable means the local ffmpeg cannot judge the file.
	verifyUnavailable
)

// verifyUnavailableMarkers identify failures caused by the local ffmpeg build
// or environment rather than by the downloaded bytes.
var verifyUnavailableMarkers = []string{
	"decoder (codec",
	"decoder not found",
	"unknown decoder",
	"no decoder found",
	"unsupported codec",
	"not implemented in ffmpeg",
	"unknown encoder",
	"no such filter",
	"protocol not found",
	"does not support seeking",
	"cannot seek",
	"seek to position",
}

// verifyCorruptionMarkers identify definite corrupt or truncated media.
var verifyCorruptionMarkers = []string{
	"moov atom not found",
	"file ended prematurely",
	"truncated",
	"partial file",
	"invalid data found when processing input",
	"invalid nal unit size",
	"error splitting the input into nal units",
	"packet corrupt",
	"corrupt",
	"error while decoding stream",
	"error submitting packet to decoder: invalid data",
	"invalid frame size",
	"could not find codec parameters",
	"error opening input",
}

// verifyTruncationMarkers are the subset safe to trust at the tail. Decoder
// noise from seeking into the middle of a GOP is common on valid files, so the
// tail only fails on container-level evidence of a missing or short file.
var verifyTruncationMarkers = []string{
	"moov atom not found",
	"file ended prematurely",
	"truncated",
	"partial file",
	"error opening input",
}

func classifyVerificationOutput(stderr string) verifyVerdict {
	msg := strings.ToLower(stderr)
	for _, marker := range verifyUnavailableMarkers {
		if strings.Contains(msg, marker) {
			return verifyUnavailable
		}
	}
	for _, marker := range verifyCorruptionMarkers {
		if strings.Contains(msg, marker) {
			return verifyCorrupt
		}
	}
	return verifyPassed
}

func classifyTailOutput(stderr string) verifyVerdict {
	msg := strings.ToLower(stderr)
	for _, marker := range verifyTruncationMarkers {
		if strings.Contains(msg, marker) {
			return verifyCorrupt
		}
	}
	return verifyPassed
}

func ffmpegErrorText(stderr string, err error) string {
	if msg := strings.TrimSpace(stderr); msg != "" {
		return msg
	}
	return err.Error()
}

func downloadParallelism() int {
	n := runtime.NumCPU() * 2
	if n < 16 {
		n = 16
	}
	if n > 64 {
		n = 64
	}
	return n
}

var windowsReservedNames = map[string]struct{}{
	"CON": {}, "PRN": {}, "AUX": {}, "NUL": {},
	"COM1": {}, "COM2": {}, "COM3": {}, "COM4": {}, "COM5": {},
	"COM6": {}, "COM7": {}, "COM8": {}, "COM9": {},
	"LPT1": {}, "LPT2": {}, "LPT3": {}, "LPT4": {}, "LPT5": {},
	"LPT6": {}, "LPT7": {}, "LPT8": {}, "LPT9": {},
}

func sanitizeDownloadTitle(title string) string {
	var b strings.Builder
	b.Grow(len(title))
	inSpace := false
	for _, r := range title {
		switch {
		case r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|':
			b.WriteByte('-')
			inSpace = false
		case r == '\n' || r == '\r' || r == '\t' || r == ' ':
			if !inSpace && b.Len() > 0 {
				b.WriteByte(' ')
				inSpace = true
			}
		case r >= 32 && r != 127:
			b.WriteRune(r)
			inSpace = false
		}
	}
	cleaned := strings.TrimSpace(b.String())
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		return "download"
	}
	base := strings.TrimSuffix(cleaned, filepath.Ext(cleaned))
	if _, isReserved := windowsReservedNames[strings.ToUpper(base)]; isReserved {
		return "download_" + cleaned
	}
	return cleaned
}

func splitTitleExt(title string) (string, string) {
	safeTitle := sanitizeDownloadTitle(title)
	ext := strings.ToLower(filepath.Ext(safeTitle))
	if _, ok := knownMediaExts[ext]; !ok {
		ext = ""
	}
	baseTitle := strings.TrimSuffix(safeTitle, ext)
	if strings.TrimSpace(baseTitle) == "" {
		baseTitle = "download"
	}
	return baseTitle, ext
}

// SplitTitleExt sanitizes title and returns its base title and media extension.
func SplitTitleExt(title string) (string, string) {
	return splitTitleExt(title)
}

func ensureOutputDir(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return fmt.Errorf("output directory is empty")
	}
	return os.MkdirAll(dir, 0o755)
}

// YTDLPDownloader fetches media by shelling out to yt-dlp, parsing its
// progress output into DownloadProgress callbacks. It tries the request's
// sources in order until one succeeds.
type YTDLPDownloader struct{}

var _ Downloader = (*YTDLPDownloader)(nil)

// NewYTDLPDownloader constructs the yt-dlp engine.
func NewYTDLPDownloader() *YTDLPDownloader { return &YTDLPDownloader{} }

// Download fetches req.Sources in order until one succeeds, streaming
// parsed progress to req.Progress.
func (d *YTDLPDownloader) Download(ctx context.Context, req DownloadRequest) error {
	if len(req.Sources) == 0 {
		return fmt.Errorf("ytdlp: no sources provided")
	}

	if _, err := exec.LookPath("yt-dlp"); err != nil {
		return fmt.Errorf("yt-dlp: binary not found in PATH: %w", err)
	}

	baseTitle, _ := splitTitleExt(req.Title)
	existingSize := d.findOutputSize(req.OutputDir, baseTitle)
	if existingSize != "" {
		ytdlpLog.Info("output exists; skipping download")
		if req.Progress != nil {
			req.Progress(DownloadProgress{Percent: 1.0, TotalSize: existingSize})
		}
		return nil
	}

	tempDir := req.TempDir
	if tempDir == "" {
		tempDir = filepath.Join(req.OutputDir, ".tmp")
	}
	req.TempDir = tempDir

	if err := ensureOutputDir(req.OutputDir); err != nil {
		return fmt.Errorf("ytdlp: create output directory: %w", err)
	}
	if err := ensureOutputDir(tempDir); err != nil {
		return fmt.Errorf("ytdlp: create temp directory: %w", err)
	}
	if req.Progress != nil {
		req.Progress(DownloadProgress{Percent: 0.0})
	}

	var errs []error
	seenSources := make(map[string]struct{}, len(req.Sources))
	for i, source := range req.Sources {
		if err := ctx.Err(); err != nil {
			return err
		}

		source.URL = strings.TrimSpace(source.URL)
		if source.URL == "" {
			continue
		}
		key := source.TransportIdentity()
		if _, ok := seenSources[key]; ok {
			continue
		}
		seenSources[key] = struct{}{}

		downloadSource := source
		// A preserved manifest is the only URL that carries separate audio
		// renditions; downloading the variant alone yields video-only files.
		if manifestURL := strings.TrimSpace(source.ManifestURL); manifestURL != "" {
			downloadSource.URL = manifestURL
		}

		ytdlpLog.Info("trying source",
			"index", i+1, "total", len(req.Sources),
			"resolver", source.Resolver, "quality", source.Quality,
			"strategy", downloadStrategy(downloadSource))
		err := d.downloadSource(ctx, req, downloadSource)
		if err == nil {
			if req.Verify {
				if req.Progress != nil {
					finalSize := d.findOutputSize(req.OutputDir, baseTitle)
					req.Progress(DownloadProgress{Percent: 1.0, TotalSize: finalSize, Speed: "verifying", ETA: "verifying..."})
				}
				if err := d.verifyFile(ctx, req.OutputDir, baseTitle); err != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					if errors.Is(err, errVerificationFileMissing) {
						return fmt.Errorf("source %d (%s): %w", i+1, source.Quality, err)
					}
					if errors.Is(err, errVerificationUnavailable) {
						ytdlpLog.Warn("download integrity check unavailable; keeping file", "index", i+1, "total", len(req.Sources), "err", err)
					} else {
						d.removeDownloadedFile(req.OutputDir, baseTitle)
						d.CleanupPartial(req.OutputDir, req.Title, req.TempDir)
						errs = append(errs, fmt.Errorf("source %d (%s): integrity check failed: %w", i+1, source.Quality, err))
						ytdlpLog.Warn("source failed integrity check; trying next", "index", i+1, "total", len(req.Sources), "err", err)
						continue
					}
				}
			}
			if req.Progress != nil {
				finalSize := d.findOutputSize(req.OutputDir, baseTitle)
				req.Progress(DownloadProgress{Percent: 1.0, TotalSize: finalSize})
			}
			ytdlpLog.Info("download complete", "title", req.Title, "source", i+1)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Preserve .aria2 control files so the next source can resume.
		d.CleanupPartial(req.OutputDir, req.Title, req.TempDir)
		errs = append(errs, fmt.Errorf("source %d (%s): %w", i+1, source.Quality, err))
		ytdlpLog.Warn("source failed; trying next", "index", i+1, "total", len(req.Sources), "err", err)
	}

	if len(errs) == 0 {
		return fmt.Errorf("ytdlp: no usable sources provided")
	}
	return fmt.Errorf("ytdlp: all %d usable sources failed: %w", len(errs), errors.Join(errs...))
}

func (d *YTDLPDownloader) findOutputPath(outputDir, baseTitle string) string {
	entries, err := os.ReadDir(outputDir)
	if err != nil {
		return ""
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		ext := strings.ToLower(filepath.Ext(name))
		if _, ok := knownMediaExts[ext]; !ok {
			continue
		}
		nameWithoutExt := strings.TrimSuffix(name, filepath.Ext(name))
		if !strings.EqualFold(nameWithoutExt, baseTitle) {
			continue
		}
		path := filepath.Join(outputDir, name)
		if _, err := os.Stat(path + ".aria2"); err == nil {
			continue
		}
		info, err := entry.Info()
		if err == nil && info.Size() > 0 {
			return path
		}
	}

	return ""
}

func (d *YTDLPDownloader) findOutputSize(outputDir, baseTitle string) string {
	path := d.findOutputPath(outputDir, baseTitle)
	if path == "" {
		return ""
	}
	if info, err := os.Stat(path); err == nil && info.Size() > 1024*1024 {
		return formatFileSize(info.Size())
	}
	return ""
}

func (d *YTDLPDownloader) removeDownloadedFile(outputDir, baseTitle string) {
	if path := d.findOutputPath(outputDir, baseTitle); path != "" {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			ytdlpLog.Debug("remove corrupt download failed", "file", path, "err", err)
		}
	}
}

func (d *YTDLPDownloader) verifyFile(ctx context.Context, outputDir, baseTitle string) error {
	path := d.findOutputPath(outputDir, baseTitle)
	if path == "" {
		return fmt.Errorf("%w: output file not found", errVerificationFileMissing)
	}

	if _, err := exec.LookPath("ffmpeg"); err != nil {
		ytdlpLog.Debug("ffmpeg not found in PATH; skipping video integrity check", "path", path)
		return nil //nolint:nilerr // optional check skipped when ffmpeg is not installed
	}

	// Bound verification time so it never hangs or freezes Kari (e.g. on WSL with slow I/O).
	verifyCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	headCmd := exec.CommandContext(verifyCtx, "ffmpeg", "-v", "error", "-xerror", "-nostdin", "-i", path, "-t", "3", "-f", "null", "-")
	var headStderr bytes.Buffer
	headCmd.Stderr = &headStderr
	if err := headCmd.Run(); err != nil {
		if verifyCtx.Err() != nil {
			return fmt.Errorf("%w: video integrity check timed out: %w", errVerificationUnavailable, verifyCtx.Err())
		}
		errMsg := ffmpegErrorText(headStderr.String(), err)
		switch classifyVerificationOutput(errMsg) {
		case verifyCorrupt:
			return fmt.Errorf("video integrity check failed: %s", errMsg)
		case verifyUnavailable:
			return fmt.Errorf("%w: %s", errVerificationUnavailable, errMsg)
		default:
			return fmt.Errorf("%w: %s", errVerificationUnavailable, errMsg)
		}
	}
	if classifyVerificationOutput(headStderr.String()) == verifyCorrupt {
		return fmt.Errorf("video integrity check failed: %s", strings.TrimSpace(headStderr.String()))
	}

	tailCmd := exec.CommandContext(verifyCtx, "ffmpeg", "-v", "error", "-xerror", "-nostdin", "-sseof", "-3", "-i", path, "-t", "3", "-f", "null", "-")
	var tailStderr bytes.Buffer
	tailCmd.Stderr = &tailStderr
	if err := tailCmd.Run(); err != nil {
		if verifyCtx.Err() != nil {
			return fmt.Errorf("%w: video integrity check timed out: %w", errVerificationUnavailable, verifyCtx.Err())
		}
		errMsg := ffmpegErrorText(tailStderr.String(), err)
		if strings.Contains(errMsg, "does not support seeking") || strings.Contains(errMsg, "cannot seek") || strings.Contains(errMsg, "seek to position") {
			ytdlpLog.Debug("container does not support tail seek; head verified successfully", "path", path, "err", errMsg)
			return nil
		}
		if classifyTailOutput(errMsg) == verifyCorrupt {
			return fmt.Errorf("video integrity check failed: %s", errMsg)
		}
		ytdlpLog.Debug("tail verification inconclusive; head verified successfully", "path", path, "err", errMsg)
		return nil
	}

	if classifyTailOutput(tailStderr.String()) == verifyCorrupt {
		return fmt.Errorf("video integrity check failed: file ended prematurely (truncated download)")
	}

	return nil
}

func formatFileSize(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%dB", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %cB", float64(bytes)/float64(div), "KMGTPE"[exp])
}

func (d *YTDLPDownloader) downloadSource(ctx context.Context, req DownloadRequest, source provider.MediaSource) error {
	strategy := downloadStrategy(source)
	err := d.downloadWithStrategy(ctx, req, source, strategy)
	if err == nil || strategy != "aria2c" || ctx.Err() != nil {
		return err
	}

	ytdlpLog.Debug("aria2c strategy failed; retrying natively", "resolver", source.Resolver)
	d.CleanupPartial(req.OutputDir, req.Title, req.TempDir)
	return d.downloadWithStrategy(ctx, req, source, "native")
}

func (d *YTDLPDownloader) downloadWithStrategy(
	ctx context.Context,
	req DownloadRequest,
	source provider.MediaSource,
	strategy string,
) error {
	if strategy == "aria2c" {
		if _, err := exec.LookPath("aria2c"); err != nil {
			return fmt.Errorf("aria2c: binary not found: %w", err)
		}
		baseTitle, _ := splitTitleExt(req.Title)
		adl := &Aria2Downloader{}
		return adl.Download(ctx, source, req.OutputDir, req.TempDir, baseTitle, req.Progress)
	}

	baseTitle, _ := splitTitleExt(req.Title)
	args := []string{
		"-P", "home:" + req.OutputDir,
		"-P", "temp:" + req.TempDir,
		"-o", baseTitle + ".%(ext)s",
		"--concurrent-fragments", strconv.Itoa(downloadParallelism()),
		// Resume from .part files when a paused download restarts.
		"--continue",
		"--retries", "10",
		"--fragment-retries", "10",
		"--retry-sleep", "http:exp=1:10",
		"--retry-sleep", "fragment:exp=1:10",
		"--buffer-size", "1M",
		"--socket-timeout", "30",
		"--hls-use-mpegts",
		"--newline",
		"--progress-template", "download:KARI_PROGRESS:%(progress._percent_str)s|FRAG:%(progress.fragment_index)s/%(progress.fragment_count)s|TOTAL:%(progress._total_bytes_str)s|TOTAL_EST:%(progress._total_bytes_estimate_str)s|SPEED:%(progress._speed_str)s|ETA:%(progress._eta_str)s|DOWNLOADED:%(progress._downloaded_bytes_str)s",
		"--progress-delta", "0.5",
		"--match-filters", "!is_live & duration >? 60",
	}

	if selector := formatSelector(source); selector != "" {
		args = append(args, "-f", selector)
	}
	if ua := strings.TrimSpace(source.UserAgent); ua != "" {
		args = append(args, "--user-agent", ua)
	}
	if ref := strings.TrimSpace(source.Referer); ref != "" {
		args = append(args, "--referer", ref)
	}
	for _, header := range sourceHeaders(source) {
		if strings.HasPrefix(header, "User-Agent: ") {
			continue
		}
		args = append(args, "--add-headers", header)
	}

	args = append(args, source.URL)
	ytdlpLog.Debug("download start", "title", req.Title, "quality", source.Quality, "strategy", strategy)

	cmd := exec.CommandContext(ctx, "yt-dlp", args...)
	// Force unbuffered Python stdout so progress lines arrive immediately.
	cmd.Env = append(os.Environ(), "PYTHONUNBUFFERED=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("ytdlp: stdout pipe: %w", err)
	}
	var stderrBuf bytes.Buffer
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("ytdlp: stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("ytdlp: start: %w", err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	var maxProgress atomic.Int64

	scanPipe := func(pipe io.Reader, isStderr bool, scanErr *error) {
		defer wg.Done()
		scanner := bufio.NewScanner(pipe)
		defer func() {
			*scanErr = scanner.Err()
		}()
		for scanner.Scan() {
			line := scanner.Text()
			if isStderr {
				stderrBuf.Write(append([]byte(line), '\n'))
			}
			if req.Progress != nil {
				if ematches := extendedProgressRe.FindStringSubmatch(line); len(ematches) > 1 {
					pctStr := ematches[1]
					fragStr := ematches[2]
					totalSize := strings.TrimSpace(ematches[3])
					totalSizeEst := strings.TrimSpace(ematches[4])
					speed := strings.TrimSpace(ematches[5])
					eta := strings.TrimSpace(ematches[6])
					downloaded := strings.TrimSpace(ematches[7])

					var p float64
					var parsed bool

					// 1. If fragmented HLS/DASH, fragment count gives exact overall percentage
					if strings.Contains(fragStr, "/") {
						parts := strings.Split(fragStr, "/")
						if len(parts) == 2 {
							cur, err1 := strconv.Atoi(parts[0])
							total, err2 := strconv.Atoi(parts[1])
							if err1 == nil && err2 == nil && total > 0 && cur >= 0 {
								p = float64(cur) / float64(total)
								parsed = true
							}
						}
					}

					// 2. Direct file percentage fallback
					if !parsed {
						cleanPct := strings.TrimSpace(strings.TrimSuffix(pctStr, "%"))
						if val, err := strconv.ParseFloat(cleanPct, 64); err == nil {
							p = val / 100.0
							parsed = true
						}
					}

					if parsed {
						if totalSize == "N/A" || totalSize == "Unknown" || totalSize == "" {
							totalSize = totalSizeEst
						}
						if totalSize == "N/A" || totalSize == "Unknown" {
							totalSize = ""
						}
						if speed == "Unknown B/s" || speed == "N/A" || speed == "Unknown" || speed == "" {
							speed = ""
						}
						if eta == "Unknown" || eta == "N/A" || eta == "" {
							eta = ""
						}
						if downloaded == "N/A" || downloaded == "Unknown" {
							downloaded = ""
						}
						current := int64(p * 10000)
						for {
							old := maxProgress.Load()
							if current < old {
								p = float64(old) / 10000.0
								break
							}
							if current == old || maxProgress.CompareAndSwap(old, current) {
								break
							}
						}
						req.Progress(DownloadProgress{Percent: p, TotalSize: totalSize, Speed: speed, Downloaded: downloaded, ETA: eta})
					}
				} else if matches := progressRe.FindStringSubmatch(line); len(matches) > 1 {
					if val, err := strconv.ParseFloat(matches[1], 64); err == nil {
						p := val / 100.0
						current := int64(p * 10000)
						for {
							old := maxProgress.Load()
							if current < old {
								p = float64(old) / 10000.0
								break
							}
							if current == old || maxProgress.CompareAndSwap(old, current) {
								break
							}
						}
						req.Progress(DownloadProgress{Percent: p})
					}
				}
			}
		}
	}
	var stdoutScanErr, stderrScanErr error
	go scanPipe(stdout, false, &stdoutScanErr)
	go scanPipe(stderr, true, &stderrScanErr)

	wg.Wait()
	err = cmd.Wait()

	if err != nil {
		return fmt.Errorf("ytdlp: failed: %w, stderr: %s", err, stderrBuf.String())
	}
	if scanErr := errors.Join(stdoutScanErr, stderrScanErr); scanErr != nil {
		return fmt.Errorf("ytdlp: read output: %w", scanErr)
	}
	if req.TempDir != "" && req.TempDir != req.OutputDir {
		_ = os.RemoveAll(req.TempDir)
	}
	return nil
}

// CleanupPartial removes ALL partial artifacts of a cancelled or failed
// download: yt-dlp resume files (.part, .ytdl, .part-Frag) always, and for
// aria2 the .aria2 control file plus the media file it checkpoints — a media
// file with a control file beside it is by definition incomplete. A pause
// must NOT call this: the control file is the resume anchor.
// Additional directories (such as tempDir) can be passed in tempDirs.
func (d *YTDLPDownloader) CleanupPartial(outputDir, title string, tempDirs ...string) {
	cleanOutputDir := filepath.Clean(outputDir)
	d.cleanupDir(cleanOutputDir, title)

	dirs := make([]string, 0, 1+len(tempDirs))
	dirs = append(dirs, filepath.Join(cleanOutputDir, ".tmp"))
	dirs = append(dirs, tempDirs...)

	seen := map[string]struct{}{cleanOutputDir: {}}
	for _, dir := range dirs {
		dir = filepath.Clean(dir)
		if _, ok := seen[dir]; ok {
			continue
		}
		seen[dir] = struct{}{}
		d.cleanupDir(dir, title)
		_ = os.Remove(dir)
	}
}

func (d *YTDLPDownloader) cleanupDir(dir, title string) {
	baseTitle, _ := splitTitleExt(title)
	files, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, f := range files {
		if f.IsDir() {
			continue
		}
		name := f.Name()
		if !strings.HasPrefix(name, baseTitle) {
			continue
		}
		full := filepath.Join(dir, name)
		switch {
		case strings.HasSuffix(name, ".aria2"):
			// Control file + the incomplete media it belongs to.
			if err := os.Remove(full); err != nil {
				ytdlpLog.Debug("cleanup aria2 control remove failed", "file", name, "err", err)
			}
			if err := os.Remove(strings.TrimSuffix(full, ".aria2")); err != nil && !os.IsNotExist(err) {
				ytdlpLog.Debug("cleanup aria2 partial media remove failed", "file", name, "err", err)
			}
		case strings.HasSuffix(name, ".part"),
			strings.HasSuffix(name, ".ytdl"),
			strings.Contains(name, ".part-Frag"):
			if err := os.Remove(full); err != nil {
				ytdlpLog.Debug("cleanup remove failed", "file", name, "err", err)
			}
		}
	}
}

// sourceHeaders derives the header list passed to yt-dlp directly from the
// provider source. Explicit addon headers win over derived ones, and Origin is
// inferred from Referer only when the provider has not suppressed it.
func sourceHeaders(source provider.MediaSource) []string {
	h := make(http.Header)
	if ua := strings.TrimSpace(source.UserAgent); ua != "" {
		h.Set("User-Agent", ua)
	}
	if ref := strings.TrimSpace(source.Referer); ref != "" {
		h.Set("Referer", ref)
	}
	if cookie := strings.TrimSpace(source.CookieHeader); cookie != "" {
		h.Set("Cookie", cookie)
	}
	for key, value := range source.ExtraHeaders {
		name := http.CanonicalHeaderKey(strings.TrimSpace(key))
		if name == "" || h.Get(name) != "" {
			continue
		}
		h.Set(name, value)
	}
	if h.Get("Origin") == "" && !source.SuppressOrigin {
		if origin := originFromReferer(strings.TrimSpace(source.Referer)); origin != "" {
			h.Set("Origin", origin)
		}
	}

	headers := []string{}
	// Fixed order keeps yt-dlp args deterministic for logs and tests.
	for _, name := range []string{"User-Agent", "Referer", "Origin", "Cookie"} {
		for _, value := range h.Values(name) {
			headers = append(headers, name+": "+value)
		}
	}
	var extra []string
	for name, values := range h {
		switch name {
		case "User-Agent", "Referer", "Origin", "Cookie":
			continue
		}
		for _, value := range values {
			extra = append(extra, name+": "+value)
		}
	}
	sort.Strings(extra)
	return append(headers, extra...)
}

// originFromReferer extracts scheme://host from a Referer URL so Origin is
// never sent as a full path, which some CDNs reject.
func originFromReferer(referer string) string {
	for i := 0; i < len(referer); i++ {
		if referer[i] == ':' && i+3 <= len(referer) && referer[i+1] == '/' && referer[i+2] == '/' {
			end := strings.IndexAny(referer[i+3:], "/?#")
			if end == -1 {
				return referer
			}
			return referer[:i+3+end]
		}
	}
	return ""
}

func isHLSSource(source provider.MediaSource) bool {
	sourceType := strings.ToLower(strings.TrimSpace(source.Type))
	if sourceType == provider.SourceTypeHLS || sourceType == provider.SourceTypeM3U8 {
		return true
	}

	url := strings.ToLower(source.URL)
	pathEnd := strings.IndexAny(url, "?#")
	if pathEnd >= 0 {
		url = url[:pathEnd]
	}
	return strings.HasSuffix(url, ".m3u8")
}

// formatSelector returns the yt-dlp format selector for manifest-backed
// sources, or "" when the source has no separate manifest to select from.
func formatSelector(source provider.MediaSource) string {
	if strings.TrimSpace(source.ManifestURL) == "" {
		return ""
	}
	height := 0
	if source.Height > 0 {
		height = source.Height
	}
	language := lang.Normalize(source.PreferredAudio)
	video := "bestvideo"
	if height > 0 {
		video = fmt.Sprintf("bestvideo[height<=%d]", height)
	}
	switch {
	case height > 0 && language != "":
		return fmt.Sprintf("%s+bestaudio[language=%s]/%s+bestaudio/best[height<=%d]/best", video, language, video, height)
	case height > 0:
		return fmt.Sprintf("%s+bestaudio/best[height<=%d]/best", video, height)
	case language != "":
		return fmt.Sprintf("%s+bestaudio[language=%s]/%s+bestaudio/best", video, language, video)
	default:
		return "bestvideo+bestaudio/best"
	}
}

func downloadStrategy(source provider.MediaSource) string {
	if isHLSSource(source) {
		return "native-hls"
	}

	sourceType := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(source.Type)), ".")
	if _, ok := knownMediaExts["."+sourceType]; ok {
		if _, err := exec.LookPath("aria2c"); err == nil {
			return "aria2c"
		}
	}
	return "native"
}
