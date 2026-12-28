package tui

import (
	"context"
	"fmt"
	"sort"

	"kari/internal/downloader"
	"kari/internal/filter"
	"kari/internal/history"
	"kari/internal/lang"
	"kari/internal/logging"
	"kari/internal/model"
	"kari/internal/player"
	"kari/internal/provider"
	"kari/internal/service"
	"kari/internal/timeouts"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

func (m *modelImpl) searchCmd(opID int, query string) tea.Cmd {
	if m.searchQueryCancel != nil {
		m.searchQueryCancel()
		m.searchQueryCancel = nil
	}
	parent := m.appCtx
	if parent == nil {
		parent = context.Background()
	}
	searchCtx, cancel := context.WithCancel(parent)
	m.searchQueryCancel = cancel

	mode := m.appMode
	cacheable := !m.modeFeatures().NoCachedSearches
	cacheGeneration := m.searchCacheGeneration.Load()
	return func() tea.Msg {
		cacheKey := fmt.Sprintf("%s:%s", mode, query)
		if cacheable && cacheGeneration == m.searchCacheGeneration.Load() {
			if entry, ok := m.searchCache.Get(cacheKey); ok {
				serviceKey := fmt.Sprintf("%s:%s", mode, strings.ToLower(strings.TrimSpace(query)))
				if m.mediaService == nil || !m.mediaService.SearchBackfillFresh(serviceKey, entry.cachedAt) {
					logging.Debug("search cache hit", "mode", mode, "query", query)
					return searchDoneMsg{results: entry.results, usedQuery: entry.usedQuery, warnings: entry.warnings, opID: opID, err: nil}
				}
				logging.Debug("search cache bypassed for fresh backfill", "mode", mode, "query", query)
			}
		}

		logging.Debug("search start", "mode", mode, "query", query)
		results, usedQuery, warnings, err := m.mediaService.Search(searchCtx, mode, query)
		if err == nil && cacheable && len(warnings) == 0 && cacheGeneration == m.searchCacheGeneration.Load() {
			m.searchCache.Set(cacheKey, searchCacheEntry{
				results:   results,
				usedQuery: usedQuery,
				warnings:  warnings,
				cachedAt:  time.Now(),
			})
		}

		return searchDoneMsg{results: results, usedQuery: usedQuery, warnings: warnings, opID: opID, err: err}
	}
}

// liveAvailabilityCmd probes the live results in the background and returns
// the subset that still has a reachable source. It runs detached so a new
// search cannot cancel a check and hide results with a false verdict; the
// receiver discards stale answers by operation id.
func (m *modelImpl) liveAvailabilityCmd(opID int, results []provider.SearchResult) tea.Cmd {
	if m.mediaService == nil || len(results) == 0 {
		return nil
	}
	svc := m.mediaService
	probeResults := append([]provider.SearchResult(nil), results...)
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), timeouts.LiveAvailability)
		defer cancel()
		return liveAvailabilityMsg{results: svc.FilterAvailableLive(ctx, probeResults), opID: opID}
	}
}

func (m *modelImpl) episodesCmd(opID int, series provider.SearchResult) tea.Cmd {
	mode := m.appMode
	audioMode := m.audioMode
	return func() tea.Msg {
		results, err := m.mediaService.FetchEpisodes(m.appCtx, mode, series, audioMode)
		return episodesDoneMsg{results: results, opID: opID, err: err}
	}
}

func (m *modelImpl) historyContinueEpisodesCmd(opID int, group history.Group, series provider.SearchResult, mode provider.ContentType) tea.Cmd {
	audioMode := m.audioMode
	return func() tea.Msg {
		results, err := m.mediaService.FetchEpisodes(m.appCtx, mode, series, audioMode)
		return historyContinueEpisodesMsg{group: group, results: results, opID: opID, err: err}
	}
}

// resolveCmd resolves sources, skipping exclude providers that already
// delivered: retries only ask the failed ones again, never the
// successful. Fresh loads pass nil.
func (m *modelImpl) resolveCmd(opID int, series provider.SearchResult, episode provider.Episode, exclude, retry []string) tea.Cmd {
	tuiLog.Debug("resolve starting", "opID", opID, "series", series.Title, "episode", episode.Title, "exclude", exclude, "retry", retry)
	mode := m.appMode
	if m.resolveCancel != nil {
		m.resolveCancel()
	}
	parent := m.appCtx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	m.resolveCancel = cancel
	updates := make(chan tea.Msg, 1)
	m.resolveChan = updates
	mediaService := m.mediaService

	return tea.Batch(
		func() tea.Msg {
			defer cancel()
			defer close(updates)
			onResult := func(resolved model.ResolvedMedia) {
				msg := resolveProgressMsg{resolved: resolved, opID: opID}
				select {
				case updates <- msg:
					return
				default:
				}
				select {
				case <-updates:
				default:
				}
				select {
				case updates <- msg:
				case <-ctx.Done():
				}
			}
			resolved, err := mediaService.Resolve(ctx, mode, series, episode, onResult,
				service.ResolveOptions{Exclude: exclude, Retry: retry})
			select {
			case updates <- resolveDoneMsg{resolved: resolved, opID: opID, err: err}:
			case <-ctx.Done():
			}
			return resolveWorkerDoneMsg{}
		},
		m.resolveSubscription(),
	)
}

func (m *modelImpl) cancelResolve() {
	if m.resolveCancel != nil {
		m.resolveCancel()
		m.resolveCancel = nil
	}
}

func (m *modelImpl) invalidateSubtitleSync() {
	m.subtitleOpID = 0
	m.subtitleResolverUsed = ""
	m.subtitleLangUsed = ""
	m.subtitleSourceUsed = ""
	m.subtitlePoolSize = 0
	m.subtitlePoolComplete = false
	if m.resolved != nil {
		m.resolved.SelectedSubtitle = nil
	}
}

// triggerSubtitleSync fetches subtitles in the background, starting on
// the first resolve progress snapshot rather than waiting for every
// provider: play starts from sources alone and the track attaches when
// it arrives (onSubtitleDone). A grown subtitle pool re-triggers the
// fetch while nothing usable came out of the earlier partial pool yet,
// so late provider tracks still get tried.
func (m *modelImpl) triggerSubtitleSync() tea.Cmd {
	if m.resolved == nil {
		return nil
	}
	if !m.subtitlesWanted() {
		m.invalidateSubtitleSync()
		return nil
	}
	if m.subtitleService == nil {
		return nil
	}
	src, ok := m.selectedPlaybackSource()
	if !ok {
		return nil
	}

	hasSecuredProviderTrack := m.resolved.SelectedSubtitle != nil && strings.TrimSpace(m.resolved.SelectedSubtitle.SourceID) != ""
	sourceOrTargetChanged := src.Resolver != m.subtitleResolverUsed ||
		m.subtitleLanguage != m.subtitleLangUsed ||
		src.URL != m.subtitleSourceUsed
	targetChanged := sourceOrTargetChanged ||
		(subtitleResolutionComplete(*m.resolved) && !m.subtitlePoolComplete && !hasSecuredProviderTrack) ||
		(len(m.rawSubtitles) > m.subtitlePoolSize && m.subtitleOpID == 0 && !hasSecuredProviderTrack)
	if m.subtitleOpID != 0 && !sourceOrTargetChanged {
		return nil
	}
	if !targetChanged {
		return nil
	}

	m.subtitleOpID = 0
	if sourceOrTargetChanged {
		m.resolved.SelectedSubtitle = nil
	}
	m.subtitleResolverUsed = src.Resolver
	m.subtitleLangUsed = m.subtitleLanguage
	m.subtitleSourceUsed = src.URL
	m.subtitlePoolSize = len(m.rawSubtitles)
	m.subtitlePoolComplete = subtitleResolutionComplete(*m.resolved)
	opID := m.newOpID()
	m.subtitleOpID = opID
	mediaForFetch := *m.resolved
	mediaForFetch.Subtitles = append([]model.SubtitleTrack{}, m.rawSubtitles...)
	return m.subtitleFetchCmd(opID, mediaForFetch, src.Resolver, src.TransportIdentity())
}

// UI action budgets. They bound detached work started from an update handler
// so a quit can never wait on a stuck integration.
const (
	subtitleFetchTimeout = 15 * time.Second
	keyActionTimeout     = 10 * time.Second
)

func subtitleResolutionComplete(media model.ResolvedMedia) bool {
	return media.TotalResolvers <= 0 || len(media.CompletedResolvers) >= media.TotalResolvers
}

func (m *modelImpl) subtitleFetchCmd(opID int, resolved model.ResolvedMedia, preferredResolver, preferredSourceID string) tea.Cmd {
	preferredLang := m.subtitleLanguage
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.appCtx, subtitleFetchTimeout)
		defer cancel()
		track, err := m.subtitleService.FetchForSource(ctx, resolved, preferredLang, preferredResolver, preferredSourceID)
		return subtitleDoneMsg{track: track, opID: opID, err: err}
	}
}

// cancelSubtitleAdds stops any side-load belonging to the current playback
// session. Results from the cancelled commands are dropped by their session
// tag, so it is safe to call on every playback transition.
func (m *modelImpl) cancelSubtitleAdds() {
	if m.subtitleAddCancel != nil {
		m.subtitleAddCancel()
		m.subtitleAddCancel = nil
	}
	m.subtitleAddCtx = nil
}

// newSubtitleAddContext binds side-loads to one playback session.
func (m *modelImpl) newSubtitleAddContext() {
	m.cancelSubtitleAdds()
	parent := m.appCtx
	if parent == nil {
		parent = context.Background()
	}
	m.subtitleAddCtx, m.subtitleAddCancel = context.WithCancel(parent)
}

// hotAddSubtitleCmd side-loads a subtitle on Bubbletea's command runner. The
// side-loader and context are captured here so the command never reads model
// state from the goroutine it runs on.
func (m *modelImpl) hotAddSubtitleCmd(session, attempt int, path string) tea.Cmd {
	add := m.hotAddSubtitle
	if add == nil {
		add = func(ctx context.Context, path string) error {
			return player.HotAddSubtitleContext(ctx, "", path)
		}
	}
	ctx := m.subtitleAddCtx
	if ctx == nil {
		ctx = context.Background()
	}
	return func() tea.Msg {
		return subtitleHotAddResultMsg{session: session, path: path, attempt: attempt, err: add(ctx, path)}
	}
}

func (m *modelImpl) playCmd(opID int) tea.Cmd {
	if m.resolved == nil {
		return m.playCmdWithStartTime(opID, 0)
	}
	return m.playCmdWithStartTime(opID, m.resolved.StartTime)
}

func (m *modelImpl) playCmdWithStartTime(opID int, startTime float64) tea.Cmd {
	sources := m.orderedPlaybackSources()
	if m.resolved == nil || len(sources) == 0 {
		return func() tea.Msg {
			return playDoneMsg{opID: opID, err: fmt.Errorf("no playback source matches the current filters")}
		}
	}
	resolved := *m.resolved
	resolved.StartTime = startTime
	resolved.SubtitleLanguage = m.subtitleLanguage
	checked, disabled, useOriginal := m.audioPreferenceState()
	resolved.AudioLanguages = checked
	resolved.DisabledAudioLanguages = disabled
	// Sub mode starts on the original audio regardless of the language list;
	// dub, dual and every other mode still use the user's top preference.
	if useOriginal {
		resolved.AudioLanguages = nil
		resolved.DisabledAudioLanguages = nil
	}
	// Every advertised rendition stays attached so the user can switch tracks
	// in the player; the preference only decides which one starts playing.
	applyPreferredAudio(sources, checked, useOriginal)
	// The launch subtitle is already loaded; seed the set so a later resolve
	// snapshot cannot hot-add the same cached track a second time.
	m.newSubtitleAddContext()
	m.loadedSubtitlePaths = nil
	m.hotAddPendingPath = ""
	if path := strings.TrimSpace(resolved.SubtitlePath()); path != "" {
		m.loadedSubtitlePaths = map[string]struct{}{path: {}}
	}
	playerName := m.selectedPlayerName()
	providerName := ""
	if src, ok := m.selectedPlaybackSource(); ok {
		providerName = src.Resolver
		if providerName == "" {
			providerName = src.Quality
		}
	}
	nowPlaying, publishPresence := m.nowPlayingFor(resolved)
	return func() tea.Msg {
		if publishPresence {
			m.publishPresence(nowPlaying)
		}
		tuiLog.Debug("play starting", "opID", opID, "media", resolved.DisplayTitle(), "provider", providerName, "sourcesCount", len(sources), "startTime", startTime)
		tuiLog.Debug("launching playback", "media", resolved.DisplayTitle(), "player", playerName, "hasSubtitles", resolved.SubtitlePath() != "")
		result, err := m.players.PlayWithSources(sources, resolved, playerName)
		return playDoneMsg{opID: opID, provider: providerName, result: result, err: err}
	}
}

// audioPreferenceState returns the audio-language policy for the active mode:
// checked languages in picker order, disabled codes, and whether anime sub
// mode forces the source's original audio.
func (m *modelImpl) audioPreferenceState() (checked, disabled []string, useOriginal bool) {
	modePrefs := m.modePreferences(m.appMode)
	checked = checkedAudioLanguages(m.availableLanguages(), modePrefs.Audio)
	disabled = disabledAudioCodes(modePrefs.Audio)
	useOriginal = modePrefs.Track != provider.TrackDual && filter.UsesOriginalAudio(m.appMode, m.audioMode)
	return checked, disabled, useOriginal
}

// applyPreferredAudio sets each source's PreferredAudio from the checked
// languages, or the source's original language for anime sub mode.
func applyPreferredAudio(sources []provider.MediaSource, checked []string, useOriginal bool) {
	for i := range sources {
		if useOriginal {
			sources[i].PreferredAudio = filter.OriginalAudioLanguage(sources[i])
		} else if code := preferredAudioFor(sources[i], checked); code != "" {
			sources[i].PreferredAudio = code
		}
	}
}

// withDownloadAudio returns a copy of resolved whose sources carry the
// selected PreferredAudio, leaving the caller's Playback slice untouched.
func withDownloadAudio(resolved model.ResolvedMedia, checked []string, useOriginal bool) model.ResolvedMedia {
	resolved.Playback = append([]provider.MediaSource(nil), resolved.Playback...)
	applyPreferredAudio(resolved.Playback, checked, useOriginal)
	return resolved
}

// checkedAudioLanguages returns every language shown as checked in the picker,
// in picker order. The checkmark tracks Allows, not the Enabled priority list,
// so a language the user left alone (English for most users) is still a real
// preference and must not be demoted to the fallback tail.
func checkedAudioLanguages(languages []provider.AudioLanguage, pref filter.LanguagePreference) []string {
	codes := make([]string, 0, len(languages))
	seen := make(map[string]struct{}, len(languages))
	for _, l := range languages {
		if !pref.Allows(l.Code) || !pref.Allows(l.Display) {
			continue
		}
		code := lang.Normalize(l.Code)
		if code == "" {
			continue
		}
		if _, dup := seen[code]; dup {
			continue
		}
		seen[code] = struct{}{}
		codes = append(codes, code)
	}
	return codes
}

// disabledAudioCodes returns the explicit off-list in a stable order so the
// player fallback cannot prefer a language the user switched off.
func disabledAudioCodes(pref filter.LanguagePreference) []string {
	codes := make([]string, 0, len(pref.Disabled))
	for code := range pref.Disabled {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	return codes
}

// preferredAudioFor returns the first checked language the source actually
// offers, so the player starts on the user's top preference instead of the
// manifest's first rendition. Empty means none of the preferences are present.
func preferredAudioFor(src provider.MediaSource, enabled []string) string {
	return filter.PreferredAudioFor(src, enabled)
}

func (m *modelImpl) loadStartupAddonCmd(manifestURL string) tea.Cmd {
	loader := m.startupAddonLoader
	parent := m.appCtx
	if parent == nil {
		parent = context.Background()
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(parent, addonManifestTimeout)
		defer cancel()
		addon, err := loader(ctx, manifestURL)
		return startupAddonLoadedMsg{manifestURL: manifestURL, addon: addon, err: err}
	}
}

func (m *modelImpl) downloadCmd(opID int, resolved model.ResolvedMedia) tea.Cmd {
	checked, _, useOriginal := m.audioPreferenceState()
	resolved = withDownloadAudio(resolved, checked, useOriginal)
	if len(resolved.Subtitles) == 0 && len(m.rawSubtitles) > 0 {
		resolved.Subtitles = append([]model.SubtitleTrack{}, m.rawSubtitles...)
	}
	return func() tea.Msg {
		ctx, cancel := context.WithCancel(m.appCtx)
		outputDir, title := m.downloadService.OrganizedPath(resolved)

		go func() {
			defer cancel()
			err := m.downloadService.Download(ctx, resolved, func(dp downloader.DownloadProgress) {
				select {
				case m.downloadChan <- downloadProgressMsg{
					opID:       opID,
					progress:   dp.Percent,
					totalSize:  dp.TotalSize,
					speed:      dp.Speed,
					downloaded: dp.Downloaded,
					eta:        dp.ETA,
				}:
				default:
				}
			})
			select {
			case m.downloadChan <- downloadDoneMsg{opID: opID, err: err}:
			case <-ctx.Done():
			}
		}()

		return downloadStartedMsg{
			opID:      opID,
			cancel:    cancel,
			outputDir: outputDir,
			title:     title,
		}
	}
}

// preferredProviderSources moves the preferred resolver's rows ahead of the
// others for downloads. The downloader consumes plain MediaSources, so the
// rows are unwrapped after the single domain grouping pass.
func preferredProviderSources(sources []provider.MediaSource, preferred string) []provider.MediaSource {
	if preferred == "" || len(sources) < 2 {
		return sources
	}
	ranked := make([]filter.RankedSource, len(sources))
	for i, src := range sources {
		ranked[i] = filter.RankedSource{Source: src, OriginalIndex: i}
	}
	grouped := filter.GroupByProvider(ranked, preferred)
	out := make([]provider.MediaSource, len(grouped))
	for i, row := range grouped {
		out[i] = row.Source
	}
	return out
}

func (m *modelImpl) resumePendingDownloadCmd(opID int, job service.DownloadJob) tea.Cmd {
	checked, _, useOriginal := m.audioPreferenceState()
	return func() tea.Msg {
		ctx, cancel := context.WithCancel(m.appCtx)
		meta := model.ResolvedMedia{
			SeriesTitle: job.Series.Title, EpisodeTitle: job.Episode.Title,
			MediaType: job.Series.MediaType, Year: job.Series.Year,
			TMDBID: job.Series.TMDBID, SeasonNumber: job.Episode.Season,
			EpisodeNumber: job.Episode.Episode,
		}
		outputDir, title := m.downloadService.OrganizedPath(meta)
		go func() {
			defer cancel()
			if job.SearchOnResume {
				results, _, _, err := m.mediaService.Search(ctx, job.Mode, job.Series.Title)
				if err == nil {
					wanted := strings.ToLower(strings.Join(strings.Fields(job.Series.Title), " "))
					matched := false
					for _, result := range results {
						if strings.ToLower(strings.Join(strings.Fields(result.Title), " ")) == wanted {
							job.Series = result
							job.SearchOnResume = false
							matched = true
							_ = m.downloadService.SavePendingJob(job)
							break
						}
					}
					if !matched {
						err = fmt.Errorf("could not find an exact provider match for %q", job.Series.Title)
					}
				}
				if err != nil {
					select {
					case m.downloadChan <- downloadDoneMsg{opID: opID, err: err}:
					case <-ctx.Done():
					}
					return
				}
			}
			resolved, err := m.mediaService.Resolve(ctx, job.Mode, job.Series, job.Episode, nil, service.ResolveOptions{})
			if err == nil {
				resolved.Playback = preferredProviderSources(resolved.Playback, m.preferredProviderForMode(job.Mode))
				resolved = withDownloadAudio(resolved, checked, useOriginal)
				err = m.downloadService.Download(ctx, resolved, func(dp downloader.DownloadProgress) {
					select {
					case m.downloadChan <- downloadProgressMsg{opID: opID, progress: dp.Percent, totalSize: dp.TotalSize, speed: dp.Speed, downloaded: dp.Downloaded, eta: dp.ETA}:
					default:
					}
				})
			}
			select {
			case m.downloadChan <- downloadDoneMsg{opID: opID, err: err}:
			case <-ctx.Done():
			}
		}()
		return downloadStartedMsg{opID: opID, cancel: cancel, outputDir: outputDir, title: title}
	}
}

func (m *modelImpl) playDownloadedFileCmd(opID int, filePath, title string) tea.Cmd {
	playerName := m.selectedPlayerName()
	m.cancelSubtitleAdds()
	m.loadedSubtitlePaths = nil
	m.hotAddPendingPath = ""
	return func() tea.Msg {
		sources := []provider.MediaSource{{URL: filePath}}
		audioPref := m.modePreferences(m.appMode).Audio
		resolved := model.ResolvedMedia{
			SeriesTitle:            title,
			Playback:               sources,
			AudioLanguages:         checkedAudioLanguages(m.availableLanguages(), audioPref),
			DisabledAudioLanguages: disabledAudioCodes(audioPref),
		}
		result, err := m.players.PlayWithSources(sources, resolved, playerName)
		return playDoneMsg{opID: opID, provider: "local", result: result, err: err}
	}
}
