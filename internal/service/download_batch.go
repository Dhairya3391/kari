package service

import (
	"context"
	"fmt"
	"time"

	"kari/internal/downloader"
	"kari/internal/filter"
	"kari/internal/provider"
)

func (s *DownloadService) BatchDownload(
	ctx context.Context,
	series provider.SearchResult,
	episodes []provider.Episode,
	mode provider.ContentType,
	qualityMode int,
	languages map[string]bool,
	onProgress func(current, total int, epTitle string, dp downloader.DownloadProgress),
) []BatchDownloadResult {
	return s.BatchDownloadWithActive(ctx, series, episodes, mode, qualityMode, languages, nil, onProgress)
}

// BatchDownloadWithActive is BatchDownload plus onActive, which fires when
// each episode's output location is known — before its download starts — so
// callers can cancel or clean up exactly the files being written.
func (s *DownloadService) BatchDownloadWithActive(
	ctx context.Context,
	series provider.SearchResult,
	episodes []provider.Episode,
	mode provider.ContentType,
	qualityMode int,
	languages map[string]bool,
	onActive func(outputDir, title string),
	onProgress func(current, total int, epTitle string, dp downloader.DownloadProgress),
) []BatchDownloadResult {
	return s.BatchDownloadWithActiveAndPreferred(ctx, series, episodes, mode, qualityMode, languages, "", onActive, onProgress)
}

// BatchDownloadWithActiveAndPreferred also moves the preferred provider first
// after quality and language filtering.
func (s *DownloadService) BatchDownloadWithActiveAndPreferred(
	ctx context.Context,
	series provider.SearchResult,
	episodes []provider.Episode,
	mode provider.ContentType,
	qualityMode int,
	languages map[string]bool,
	preferredProvider string,
	onActive func(outputDir, title string),
	onProgress func(current, total int, epTitle string, dp downloader.DownloadProgress),
) []BatchDownloadResult {
	return s.batchDownload(ctx, series, episodes, mode, qualityMode, languages, nil, preferredProvider, onActive, onProgress)
}

// BatchDownloadWithActiveAndAudioOrder is BatchDownloadWithActiveAndPreferred
// plus enabledAudio, the user's enabled audio languages in picker priority
// order, used to choose each source's PreferredAudio rendition.
func (s *DownloadService) BatchDownloadWithActiveAndAudioOrder(
	ctx context.Context,
	series provider.SearchResult,
	episodes []provider.Episode,
	mode provider.ContentType,
	qualityMode int,
	languages map[string]bool,
	enabledAudio []string,
	preferredProvider string,
	onActive func(outputDir, title string),
	onProgress func(current, total int, epTitle string, dp downloader.DownloadProgress),
) []BatchDownloadResult {
	return s.batchDownload(ctx, series, episodes, mode, qualityMode, languages, enabledAudio, preferredProvider, onActive, onProgress)
}

func (s *DownloadService) batchDownload(
	ctx context.Context,
	series provider.SearchResult,
	episodes []provider.Episode,
	mode provider.ContentType,
	qualityMode int,
	languages map[string]bool,
	enabledAudio []string,
	preferredProvider string,
	onActive func(outputDir, title string),
	onProgress func(current, total int, epTitle string, dp downloader.DownloadProgress),
) []BatchDownloadResult {
	results := make([]BatchDownloadResult, len(episodes))
	reportProgress := func(cur, tot int, title string, dp downloader.DownloadProgress) {
		if onProgress != nil {
			onProgress(cur, tot, title, dp)
		}
	}

	for i, ep := range episodes {
		results[i].Episode = ep
		if ctx.Err() != nil {
			results[i].Err = ctx.Err()
			continue
		}

		if onActive != nil {
			onActive("", "")
		}

		current := i + 1
		epTitle := episodeResultTitle(ep)
		batchLog.Debug("batch episode starting", "current", current, "total", len(episodes), "episode", epTitle)
		reportProgress(current, len(episodes), epTitle, downloader.DownloadProgress{Percent: 0})

		resolved, err := s.mediaService.Resolve(ctx, mode, series, ep, nil, ResolveOptions{})
		if err != nil {
			reportProgress(current, len(episodes), epTitle, downloader.DownloadProgress{Percent: 1.0})
			results[i].Episode = ep
			results[i].Err = fmt.Errorf("resolve %s: %w", epTitle, err)
			continue
		}
		prefs := filter.FromLegacy(qualityMode, qualityMode, languages, "", "", false, preferredProvider).For(mode)
		useOriginal := filter.UsesOriginalAudio(mode, ep.Audio)
		if useOriginal {
			// A sub download keeps its original audio even when that language
			// is switched off in the picker; dub still obeys the filter.
			prefs.Audio = filter.NewLanguagePreference(nil, nil)
		}
		langFiltered := filter.FilterLanguages(resolved.Playback, mode, prefs.Audio)
		tiered := filter.SelectTier(langFiltered, prefs.Quality)
		if len(tiered) > 0 {
			langFiltered = tiered
		}
		if len(langFiltered) == 0 {
			reportProgress(current, len(episodes), epTitle, downloader.DownloadProgress{Percent: 1.0})
			results[i].Err = fmt.Errorf("filter %s: no playback source available", epTitle)
			continue
		}
		ranked := filter.Prepare(langFiltered, prefs, mode, nil, time.Time{})
		grouped := filter.GroupByProvider(ranked, preferredProvider)
		resolved.Playback = make([]provider.MediaSource, 0, len(grouped))
		for _, row := range grouped {
			resolved.Playback = append(resolved.Playback, row.Source)
		}
		audioOrder := enabledAudio
		if audioOrder == nil {
			audioOrder = prefs.Audio.Enabled
		}
		for i := range resolved.Playback {
			if useOriginal {
				resolved.Playback[i].PreferredAudio = filter.OriginalAudioLanguage(resolved.Playback[i])
			} else if code := filter.PreferredAudioFor(resolved.Playback[i], audioOrder); code != "" {
				resolved.Playback[i].PreferredAudio = code
			}
		}

		if onActive != nil {
			outputDir, title := s.OrganizedPath(resolved)
			onActive(outputDir, title)
		}
		if err := s.Download(ctx, resolved, func(dp downloader.DownloadProgress) {
			reportProgress(current, len(episodes), epTitle, dp)
		}); err != nil {
			reportProgress(current, len(episodes), epTitle, downloader.DownloadProgress{Percent: 1.0})
			results[i].Err = fmt.Errorf("download %s: %w", epTitle, err)
			continue
		}

		reportProgress(current, len(episodes), epTitle, downloader.DownloadProgress{Percent: 1.0})
	}

	return results
}

func episodeResultTitle(ep provider.Episode) string {
	if ep.Season > 0 && ep.Episode > 0 {
		return fmt.Sprintf("S%02dE%02d", ep.Season, ep.Episode)
	}
	if ep.Episode > 0 {
		return fmt.Sprintf("E%02d", ep.Episode)
	}
	if ep.Title != "" {
		return ep.Title
	}
	return "Unknown"
}
