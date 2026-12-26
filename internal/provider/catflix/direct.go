package catflix

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"kari/internal/config"
	"kari/internal/lang"
	"kari/internal/logging"
	"kari/internal/provider"
	"kari/internal/provider/kit"
)

var (
	reResolution        = regexp.MustCompile(`(?i)\bRESOLUTION=(\d+)x(\d+)\b`)
	reBandwidth         = regexp.MustCompile(`(?i)\bBANDWIDTH=(\d+)\b`)
	reSubtitleLabelTrim = regexp.MustCompile(`(?i)\s*(?:hi\d*|\d+)$`)
	reLaneName          = regexp.MustCompile(`^[A-Za-z0-9_-]{1,40}$`)
)

// aphroditeBackend labels Aphrodite rows in the source list.
const aphroditeBackend = "Aphrodite"

// errCapRequired marks the cap.js proof-of-work gate or a Cloudflare rate
// limit on the ZCDN and sources lanes. Those lanes are optional: the Aphrodite
// edge uses its own signed session gate and still provides playable sources, so
// this error only demotes the gated lanes. It wraps ErrNoSources so a fully
// gated upstream stays a benign "empty catalog" answer and never trips the
// provider circuit breaker, while its text still names the cause when no lane
// can serve the title.
var errCapRequired = fmt.Errorf("catflix: gated lanes unavailable (cap pass required or rate limited): %w", provider.ErrNoSources)

type zcdnResponse struct {
	Ready  bool   `json:"ready"`
	URL    string `json:"url"`
	Status string `json:"status,omitempty"`
	RB     string `json:"rb,omitempty"`
}

// aphroditeResponse is Catflix's Aphrodite content lookup result. URL is a
// short-lived HLS master on the totallyacdn.cc edge; Type is "hls" for every
// playable entry.
type aphroditeResponse struct {
	Found bool   `json:"found"`
	URL   string `json:"url"`
	Type  string `json:"type"`
}

type variantStream struct {
	URL       string
	Quality   string
	Bandwidth int
	Height    int
}

// sourceCandidate is one playable playlist discovered upstream.
// Backend identifies the lane that produced it; empty means the ZCDN edge.
// Label is the lane's own quality declaration, used when the playlist turns
// out to be a single rendition rather than a master ladder.
type sourceCandidate struct {
	URL     string
	Backend string
	Label   string
}

// laneStream is one HLS playlist a lane advertised. A lane may return a
// master ladder or a single-rendition playlist; Label disambiguates the latter.
type laneStream struct {
	URL   string
	Label string
}

type sourcesListResponse struct {
	Sources []struct {
		Name string `json:"name"`
	} `json:"sources"`
}

type laneStreamsResponse struct {
	Streams []laneStreamResponse `json:"streams"`
}

type laneStreamResponse struct {
	Kind  string `json:"kind"`
	URL   string `json:"url"`
	Label string `json:"label"`
}

func parseCoordinates(mediaID string, episode provider.Episode) (int, string, int, int, error) {
	tmdbID := episode.TMDBID
	if tmdbID <= 0 {
		var err error
		tmdbID, err = strconv.Atoi(strings.TrimSpace(mediaID))
		if err != nil {
			return 0, "", 0, 0, fmt.Errorf("invalid tmdb media ID: %w", err)
		}
		if tmdbID <= 0 {
			return 0, "", 0, 0, fmt.Errorf("invalid tmdb media ID: %q", mediaID)
		}
	}

	mediaType := provider.MediaTypeMovie
	season, epNum := 1, 1
	if episode.Season > 0 || episode.Episode > 0 {
		mediaType = provider.MediaTypeTV
		if episode.Season > 0 {
			season = episode.Season
		}
		if episode.Episode > 0 {
			epNum = episode.Episode
		}
	}
	return tmdbID, mediaType, season, epNum, nil
}

func (c *Client) newRequest(ctx context.Context, target string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("catflix request: %w", err)
	}
	req.Header.Set("User-Agent", config.DesktopUserAgent)
	req.Header.Set("Referer", c.siteBase+"/")
	req.Header.Set("Origin", c.siteBase)
	return req, nil
}

// gatedStatusError opens the gated-lane cooldown for a cap.js 401 or a
// Cloudflare 429; every other non-2xx status keeps its normal HTTP error.
func (c *Client) gatedStatusError(target string, status int) error {
	switch status {
	case http.StatusUnauthorized:
		c.markCapRequired(capCooldown)
		return errCapRequired
	case http.StatusTooManyRequests:
		c.markCapRequired(rateLimitCooldown)
		return errCapRequired
	}
	return &provider.HTTPError{Code: status, URL: target}
}

func (c *Client) fetchSources(
	ctx context.Context,
	tmdbID int,
	mediaType string,
	season, epNum int,
	updates chan<- []provider.MediaSource,
) error {
	var (
		wg             sync.WaitGroup
		masterURL      string
		zcdnErr        error
		aphroditeURL   string
		aphroditeErr   error
		laneCandidates []sourceCandidate
		lanesErr       error
		subtitles      []provider.SubtitleOption
	)

	capOpen := c.capGateOpen()

	wg.Add(4)
	go func() {
		defer wg.Done()
		if capOpen {
			masterURL, zcdnErr = c.fetchZCDN(ctx, tmdbID, mediaType, season, epNum)
		} else {
			zcdnErr = errCapRequired
		}
		if zcdnErr != nil && !errors.Is(zcdnErr, provider.ErrNoSources) {
			logging.Debug("catflix zcdn failed", "tmdb", tmdbID, "err", zcdnErr)
		}
	}()

	go func() {
		defer wg.Done()
		aphroditeURL, aphroditeErr = c.fetchAphrodite(ctx, tmdbID, mediaType, season, epNum)
		if aphroditeErr != nil && !errors.Is(aphroditeErr, provider.ErrNoSources) {
			logging.Debug("catflix aphrodite failed", "tmdb", tmdbID, "err", aphroditeErr)
		}
	}()

	go func() {
		defer wg.Done()
		if capOpen {
			laneCandidates, lanesErr = c.fetchSourceLanes(ctx, tmdbID, mediaType, season, epNum)
		} else {
			lanesErr = errCapRequired
		}
		if lanesErr != nil && !errors.Is(lanesErr, provider.ErrNoSources) {
			logging.Debug("catflix source lanes failed", "tmdb", tmdbID, "err", lanesErr)
		}
	}()

	go func() {
		defer wg.Done()
		var err error
		subtitles, err = c.fetchSubtitles(ctx, tmdbID, mediaType, season, epNum)
		if err != nil {
			logging.Debug("catflix subtitles failed", "tmdb", tmdbID, "err", err)
		}
	}()

	wg.Wait()

	candidates := make([]sourceCandidate, 0, len(laneCandidates)+2)
	if strings.TrimSpace(masterURL) != "" {
		candidates = append(candidates, sourceCandidate{URL: masterURL})
	}
	if strings.TrimSpace(aphroditeURL) != "" {
		candidates = append(candidates, sourceCandidate{URL: aphroditeURL, Backend: aphroditeBackend})
	}
	candidates = append(candidates, laneCandidates...)
	candidates = dedupeCandidates(candidates)

	if len(candidates) == 0 {
		// Genuine lane failures still surface so the circuit breaker can trip.
		for _, err := range []error{aphroditeErr, lanesErr} {
			if provider.BreakerFailure(err) {
				return err
			}
		}
		// A dead optional ZCDN lane must not turn a miss from the other lanes
		// into a provider failure; prefer their benign cause (e.g. cap gate).
		for _, err := range []error{zcdnErr, aphroditeErr, lanesErr} {
			if err != nil && !provider.BreakerFailure(err) {
				return err
			}
		}
		return provider.ErrNoSources
	}

	sources := c.buildSources(ctx, candidates, subtitles)
	if len(sources) == 0 {
		return provider.ErrNoSources
	}

	select {
	case updates <- sources:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// dedupeCandidates drops repeated playlists while preserving upstream order.
func dedupeCandidates(in []sourceCandidate) []sourceCandidate {
	out := in[:0]
	seen := make(map[string]bool, len(in))
	for _, cand := range in {
		u := strings.TrimSpace(cand.URL)
		if u == "" || seen[u] {
			continue
		}
		seen[u] = true
		out = append(out, sourceCandidate{URL: u, Backend: cand.Backend, Label: cand.Label})
	}
	return out
}

// buildSources expands every candidate playlist into quality tiers in parallel,
// keeping candidate order stable so output does not depend on response timing.
func (c *Client) buildSources(ctx context.Context, candidates []sourceCandidate, subtitles []provider.SubtitleOption) []provider.MediaSource {
	groups := make([][]provider.MediaSource, len(candidates))
	var wg sync.WaitGroup
	for i, cand := range candidates {
		wg.Add(1)
		go func(i int, cand sourceCandidate) {
			defer wg.Done()
			variants, pruned, err := c.fetchVariants(ctx, cand.URL, cand.Backend == aphroditeBackend)
			if err != nil {
				logging.Debug("catflix variant parsing failed; falling back to master", "url", logging.Redact(cand.URL), "backend", cand.Backend, "err", err)
			}
			// A pruned ladder has fake higher tiers that share media with a
			// lower variant. Keep only the genuine tiers: the master would
			// be relabeled to the fake tier by the service probe.
			groups[i] = c.candidateSourcesWithMaster(cand, variants, subtitles, !pruned)
		}(i, cand)
	}
	wg.Wait()

	sources := make([]provider.MediaSource, 0, len(candidates)*4)
	for _, group := range groups {
		sources = append(sources, group...)
	}
	return sources
}

func (c *Client) candidateSources(cand sourceCandidate, variants []variantStream, subtitles []provider.SubtitleOption) []provider.MediaSource {
	return c.candidateSourcesWithMaster(cand, variants, subtitles, true)
}

func (c *Client) candidateSourcesWithMaster(cand sourceCandidate, variants []variantStream, subtitles []provider.SubtitleOption, includeMaster bool) []provider.MediaSource {
	if len(variants) == 0 {
		if quality := laneQuality(cand.Label); quality != "" {
			return []provider.MediaSource{c.newMediaSource(cand.URL, quality, cand.Backend, subtitles)}
		}
	}

	autoLabel := "Auto (Adaptive)"
	if cand.Backend != "" {
		autoLabel = fmt.Sprintf("Auto (%s)", cand.Backend)
	}
	sources := make([]provider.MediaSource, 0, len(variants)+1)
	for _, v := range variants {
		sources = append(sources, c.newMediaSource(v.URL, v.Quality, cand.Backend, subtitles))
	}
	if includeMaster {
		// Offer the adaptive master alongside individual tiers.
		sources = append(sources, c.newMediaSource(cand.URL, autoLabel, cand.Backend, subtitles))
	}
	return sources
}

// laneQuality canonicalizes a lane's declared stream quality through the same
// height-to-label mapping the ZCDN rows use, so a 4K lane and a 4K edge tier
// cannot render as two different spellings. Unknown or absent declarations
// report an empty label so callers keep the lane name.
func laneQuality(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	height := kit.QualityHeight(raw)
	if height <= 0 {
		return ""
	}
	return resolutionLabel(height)
}

func (c *Client) newMediaSource(target, quality, backend string, subtitles []provider.SubtitleOption) provider.MediaSource {
	return provider.MediaSource{
		URL:            target,
		Quality:        quality,
		Backend:        backend,
		Type:           provider.SourceTypeHLS,
		Referer:        c.siteBase + "/",
		UserAgent:      config.DesktopUserAgent,
		SuppressOrigin: true,
		Subtitles:      subtitles,
	}
}

// fetchSourceLanes fans out across every lane the sources API advertises and
// collects their HLS playlists. One broken lane never fails the resolution.
func (c *Client) fetchSourceLanes(ctx context.Context, tmdbID int, mediaType string, season, epNum int) ([]sourceCandidate, error) {
	names, err := c.fetchLaneNames(ctx)
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, provider.ErrNoSources
	}

	results := make([][]laneStream, len(names))
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		lastErr error
	)
	for i, name := range names {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			streams, err := c.fetchLaneStreams(ctx, name, tmdbID, mediaType, season, epNum)
			if err != nil {
				if !errors.Is(err, provider.ErrNoSources) {
					mu.Lock()
					lastErr = err
					mu.Unlock()
				}
				return
			}
			results[i] = streams
		}(i, name)
	}
	wg.Wait()

	var candidates []sourceCandidate
	for i, name := range names {
		for _, stream := range results[i] {
			candidates = append(candidates, sourceCandidate{
				URL:     stream.URL,
				Backend: laneLabel(name),
				Label:   stream.Label,
			})
		}
	}
	if len(candidates) == 0 {
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, provider.ErrNoSources
	}
	return candidates, nil
}

// laneLabel turns an upstream lane identifier into a display-friendly backend name.
func laneLabel(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	runes := []rune(name)
	runes[0] = unicode.ToUpper(runes[0])
	return string(runes)
}

// fetchLaneNames asks the sources API which lanes are currently available.
func (c *Client) fetchLaneNames(ctx context.Context) ([]string, error) {
	if strings.TrimSpace(c.sourcesBase) == "" {
		return nil, provider.ErrNoSources
	}

	target := c.sourcesBase + "/sources"
	resp, cancel, err := c.gatedGetJSON(ctx, target, 8*time.Second)
	if err != nil {
		return nil, fmt.Errorf("catflix sources: %w", err)
	}
	defer cancel()
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, provider.ErrNoSources
	}
	if resp.StatusCode != http.StatusOK {
		return nil, c.gatedStatusError(target, resp.StatusCode)
	}

	var data sourcesListResponse
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, fmt.Errorf("catflix sources decode: %w", err)
	}

	names := make([]string, 0, len(data.Sources))
	for _, src := range data.Sources {
		name := strings.TrimSpace(src.Name)
		if reLaneName.MatchString(name) {
			names = append(names, name)
		}
	}
	return names, nil
}

// fetchLaneStreams resolves one lane's HLS playlists for the requested title.
func (c *Client) fetchLaneStreams(ctx context.Context, lane string, tmdbID int, mediaType string, season, epNum int) ([]laneStream, error) {
	params := url.Values{}
	params.Set("tmdb", strconv.Itoa(tmdbID))
	params.Set("type", mediaType)
	if mediaType == provider.MediaTypeTV {
		params.Set("season", strconv.Itoa(season))
		params.Set("episode", strconv.Itoa(epNum))
	}

	base, err := url.Parse(c.sourcesBase + "/")
	if err != nil {
		return nil, fmt.Errorf("parse sources base: %w", err)
	}
	target := fmt.Sprintf("%s/sources/%s?%s", c.sourcesBase, url.PathEscape(lane), params.Encode())

	resp, cancel, err := c.gatedGetJSON(ctx, target, 20*time.Second)
	if err != nil {
		return nil, fmt.Errorf("catflix lane %s: %w", lane, err)
	}
	defer cancel()
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, provider.ErrNoSources
	}
	if resp.StatusCode != http.StatusOK {
		return nil, c.gatedStatusError(target, resp.StatusCode)
	}

	var data laneStreamsResponse
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, fmt.Errorf("catflix lane %s decode: %w", lane, err)
	}

	var streams []laneStream
	for _, stream := range data.Streams {
		if stream.Kind != "" && stream.Kind != "hls" {
			continue
		}
		raw := strings.TrimSpace(stream.URL)
		if raw == "" {
			continue
		}
		ref, err := url.Parse(raw)
		if err != nil {
			continue
		}
		streams = append(streams, laneStream{
			URL:   base.ResolveReference(ref).String(),
			Label: strings.TrimSpace(stream.Label),
		})
	}
	return streams, nil
}

// fetchAphrodite asks Catflix's Aphrodite content API for the title's HLS
// master through its signed session gate. It is independent of ZCDN: a ZCDN
// miss or a missing Aphrodite entry never prevents the other from serving
// playback.
func (c *Client) fetchAphrodite(ctx context.Context, tmdbID int, mediaType string, season, epNum int) (string, error) {
	if strings.TrimSpace(c.aphroditeBase) == "" {
		return "", provider.ErrNoSources
	}

	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	var path string
	if mediaType == provider.MediaTypeTV {
		path = fmt.Sprintf("/content/tv/%d/%d/%d", tmdbID, season, epNum)
	} else {
		path = fmt.Sprintf("/content/movie/%d", tmdbID)
	}

	var data aphroditeResponse
	if err := c.contentGate.GetJSON(reqCtx, path, &data); err != nil {
		return "", err
	}

	playlist := strings.TrimSpace(data.URL)
	if !data.Found || playlist == "" || data.Type != "hls" {
		return "", provider.ErrNoSources
	}
	return playlist, nil
}

// gatedGetJSON fetches a cap-gated JSON endpoint. It mints a pass under the
// caller's context, then applies timeout only to the HTTP attempt, and retries
// once with a fresh pass when the edge rejects it with 401. The returned cancel
// must be called after the response body has been read.
func (c *Client) gatedGetJSON(ctx context.Context, target string, timeout time.Duration) (*http.Response, context.CancelFunc, error) {
	pass := c.capPass(ctx)
	for attempt := 0; ; attempt++ {
		reqCtx, cancel := context.WithTimeout(ctx, timeout)
		resp, err := c.doGatedGet(reqCtx, target, pass)
		if err != nil {
			cancel()
			return nil, nil, err
		}
		if attempt == 0 && resp.StatusCode == http.StatusUnauthorized && pass != "" && c.capSolver != nil {
			resp.Body.Close()
			cancel()
			c.capSolver.InvalidateIf(pass)
			pass = c.capPass(ctx)
			continue
		}
		return resp, cancel, nil
	}
}

// capPass returns a fresh cap pass, or an empty string when the solve fails so
// the request still goes out and its status keeps the normal error path.
func (c *Client) capPass(ctx context.Context) string {
	if c.capSolver == nil {
		return ""
	}
	pass, err := c.capSolver.Pass(ctx)
	if err != nil {
		logging.Debug("catflix cap pass failed", "err", err)
		return ""
	}
	return pass
}

// doGatedGet performs one GET with the browser headers and optional cap pass.
func (c *Client) doGatedGet(ctx context.Context, target, pass string) (*http.Response, error) {
	req, err := c.newRequest(ctx, target)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if pass != "" {
		req.Header.Set("x-cap-pass", pass)
	}
	return c.gatedClient.Do(req)
}

func (c *Client) fetchZCDN(ctx context.Context, tmdbID int, mediaType string, season, epNum int) (string, error) {
	params := url.Values{}
	params.Set("tmdb", strconv.Itoa(tmdbID))
	params.Set("type", mediaType)
	if mediaType == provider.MediaTypeTV {
		params.Set("season", strconv.Itoa(season))
		params.Set("episode", strconv.Itoa(epNum))
	}

	target := fmt.Sprintf("%s/cdn?%s", c.cdnBase, params.Encode())
	resp, cancel, err := c.gatedGetJSON(ctx, target, 12*time.Second)
	if err != nil {
		return "", fmt.Errorf("catflix cdn: %w", err)
	}
	defer cancel()
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusAccepted {
		// 202 Accepted signifies stream is currently being transcoded/built upstream.
		return "", provider.ErrNoSources
	}
	if resp.StatusCode != http.StatusOK {
		return "", c.gatedStatusError(target, resp.StatusCode)
	}

	var data zcdnResponse
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return "", fmt.Errorf("catflix decode: %w", err)
	}

	if !data.Ready || strings.TrimSpace(data.URL) == "" {
		return "", provider.ErrNoSources
	}
	masterURL := strings.TrimSpace(data.URL)
	if rb := strings.TrimSpace(data.RB); rb != "" {
		sep := "?"
		if strings.Contains(masterURL, "?") {
			sep = "&"
		}
		masterURL += sep + "_rb=" + url.QueryEscape(rb)
	}
	return masterURL, nil
}

// resolutionLabel buckets a pixel height into the shared canonical label.
func resolutionLabel(height int) string {
	return kit.QualityLabelFromHeight(height)
}

func (c *Client) fetchVariants(ctx context.Context, masterURL string, pruneDuplicates bool) ([]variantStream, bool, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	req, err := c.newRequest(reqCtx, masterURL)
	if err != nil {
		return nil, false, err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("fetch master: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, false, &provider.HTTPError{Code: resp.StatusCode, URL: masterURL}
	}

	baseURL, err := url.Parse(masterURL)
	if err != nil {
		return nil, false, fmt.Errorf("parse master url: %w", err)
	}

	var (
		scanner   = bufio.NewScanner(resp.Body)
		variants  []variantStream
		curHeight int
		curBW     int
		hasStream bool
	)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		if strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
			hasStream = true
			curHeight = 0
			curBW = 0

			if m := reResolution.FindStringSubmatch(line); len(m) == 3 {
				if h, err := strconv.Atoi(m[2]); err == nil {
					curHeight = h
				}
			}
			if m := reBandwidth.FindStringSubmatch(line); len(m) == 2 {
				if bw, err := strconv.Atoi(m[1]); err == nil {
					curBW = bw
				}
			}
			continue
		}

		if hasStream && !strings.HasPrefix(line, "#") {
			hasStream = false
			refURL, err := url.Parse(line)
			if err != nil {
				continue
			}
			fullURL := baseURL.ResolveReference(refURL).String()
			label := resolutionLabel(curHeight)
			if curHeight == 0 {
				label = "1080p"
			}

			variants = append(variants, variantStream{
				URL:       fullURL,
				Quality:   label,
				Bandwidth: curBW,
				Height:    curHeight,
			})
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, false, fmt.Errorf("scan playlist: %w", err)
	}

	// Sort variants highest resolution and bandwidth first.
	sort.Slice(variants, func(i, j int) bool {
		if variants[i].Height != variants[j].Height {
			return variants[i].Height > variants[j].Height
		}
		return variants[i].Bandwidth > variants[j].Bandwidth
	})

	pruned := false
	if pruneDuplicates {
		variants, pruned = c.pruneDuplicateVariants(ctx, variants)
	}
	return variants, pruned, nil
}

// pruneDuplicateVariants drops fake upper tiers whose variant playlist points
// at the same media path as a lower tier. Some Aphrodite masters advertise a
// 2160p rendition that serves the 1080p segments, so playback stays 1080p
// while the source row claims 4K. The lower height is kept as the honest one.
func (c *Client) pruneDuplicateVariants(ctx context.Context, variants []variantStream) ([]variantStream, bool) {
	hasHighTier := false
	for _, v := range variants {
		if v.Height > 1080 {
			hasHighTier = true
			break
		}
	}
	if len(variants) < 2 || !hasHighTier {
		return variants, false
	}
	keys := make([]string, len(variants))
	var wg sync.WaitGroup
	for i := range variants {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			keys[i] = c.variantSegmentKey(probeCtx, variants[i].URL)
		}(i)
	}
	wg.Wait()

	keep := make(map[string]int, len(variants))
	for i, key := range keys {
		if key == "" {
			continue
		}
		best, ok := keep[key]
		if !ok || variants[i].Height < variants[best].Height ||
			(variants[i].Height == variants[best].Height && variants[i].Bandwidth < variants[best].Bandwidth) {
			keep[key] = i
		}
	}

	out := make([]variantStream, 0, len(variants))
	pruned := false
	for i, v := range variants {
		if key := keys[i]; key != "" && keep[key] != i {
			pruned = true
			logging.Debug("catflix dropping duplicate variant", "quality", v.Quality, "shared_with", variants[keep[key]].Quality)
			continue
		}
		out = append(out, v)
	}
	return out, pruned
}

// variantSegmentKey returns the host and path of a variant playlist's first
// media segment, ignoring query strings because each request carries a fresh
// signature. Empty means the playlist could not be inspected.
func (c *Client) variantSegmentKey(ctx context.Context, playlistURL string) string {
	req, err := c.newRequest(ctx, playlistURL)
	if err != nil {
		return ""
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	base, err := url.Parse(playlistURL)
	if err != nil {
		return ""
	}
	scanner := bufio.NewScanner(io.LimitReader(resp.Body, 64<<10))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		ref, err := url.Parse(line)
		if err != nil {
			return ""
		}
		full := base.ResolveReference(ref)
		return strings.ToLower(full.Host) + full.Path
	}
	return ""
}

func (c *Client) fetchSubtitles(
	ctx context.Context,
	tmdbID int,
	mediaType string,
	season, epNum int,
) ([]provider.SubtitleOption, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	var target string
	if mediaType == provider.MediaTypeTV {
		target = fmt.Sprintf("%s/v1/tv/%d/%d/%d", c.subsBase, tmdbID, season, epNum)
	} else {
		target = fmt.Sprintf("%s/v1/movie/%d", c.subsBase, tmdbID)
	}

	req, err := c.newRequest(reqCtx, target)
	if err != nil {
		return nil, err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, &provider.HTTPError{Code: resp.StatusCode, URL: target}
	}

	var items []struct {
		Label string `json:"label"`
		File  string `json:"file"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		return nil, fmt.Errorf("granite decode: %w", err)
	}

	var out []provider.SubtitleOption
	seen := make(map[string]bool)

	for _, item := range items {
		u := strings.TrimSpace(item.File)
		if u == "" {
			continue
		}
		clean := strings.TrimSpace(reSubtitleLabelTrim.ReplaceAllString(item.Label, ""))
		norm := lang.Normalize(clean)
		if norm == "" {
			norm = lang.Normalize(item.Label)
		}
		if norm == "" {
			norm = "und"
		}

		key := u + ":" + norm
		if seen[key] {
			continue
		}
		seen[key] = true

		out = append(out, provider.SubtitleOption{
			URL:      u,
			Language: norm,
		})
	}

	return out, nil
}
