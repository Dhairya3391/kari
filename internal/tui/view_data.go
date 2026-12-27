package tui

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"

	"kari/internal/filter"
	"kari/internal/history"
	"kari/internal/lang"
	"kari/internal/model"
	"kari/internal/provider"
	"kari/internal/service"
	"kari/internal/termimg"
)

// sameHistoryGroups detects a replacement of the history slice without
// scanning its rows, mirroring sameSearchResults for search results.
func sameHistoryGroups(left, right []history.Group) bool {
	if len(left) != len(right) {
		return false
	}
	if len(left) == 0 {
		return true
	}
	return &left[0] == &right[0]
}

// completedDownloads returns the on-disk downloads, reusing one directory
// scan for a short window. Both the body and the keybinding builder call this
// on every frame; without the window the directory is walked twice per frame.
func (m *modelImpl) completedDownloads() []service.CompletedDownload {
	if m.downloadService == nil {
		return nil
	}
	if time.Since(m.completedDownloadsAt) < 500*time.Millisecond {
		return m.completedDownloadsCache
	}
	m.completedDownloadsCache = m.downloadService.CompletedDownloads()
	m.completedDownloadsAt = time.Now()
	return m.completedDownloadsCache
}

func (m *modelImpl) collectSearchData(width int, accent lipgloss.AdaptiveColor) SearchData {
	inputView := "› search " + strings.ToLower(string(m.appMode)) + "…"
	if m.queryInput.Focused() {
		inputView = m.queryInput.View()
	}

	return SearchData{
		Modes:        m.modes,
		ActiveMode:   m.appMode,
		InputView:    inputView,
		InputFocused: m.queryInput.Focused(),
		Loading:      m.loading,
		LoadingText:  m.loadingText,
		SpinnerFrame: m.spinner.View(),
		Width:        width,
		Accent:       accent,
	}
}

func (m *modelImpl) collectResultsData(width, height int, accent lipgloss.AdaptiveColor) ResultsData {
	visible, _ := m.visibleSeriesResults()
	pos := m.seriesList.Index()
	if pos < 0 || pos >= len(visible) {
		pos = 0
	}

	inputView, inputFocused := "", false
	if m.queryInput.Focused() {
		inputView, inputFocused = m.queryInput.View(), true
	}

	providerNames := m.providerNamesCache
	if !sameSearchResults(m.providerNamesSource, visible) || providerNames == nil {
		providerNames = make(map[string]string)
		if m.registry != nil {
			for _, r := range visible {
				if r.Provider == "" {
					continue
				}
				if _, ok := providerNames[r.Provider]; !ok {
					providerNames[r.Provider] = m.registry.DisplayName(r.Provider)
				}
			}
		}
		m.providerNamesCache = providerNames
		m.providerNamesSource = visible
	}

	// The card's poster slot is sized from the unshrunken body height so the
	// metadata beneath it stays put when a transient status/loading row adds a
	// line above the footer. m.width/m.height are the terminal dimensions;
	// the height argument is already reduced by that status row.
	cardHeight := ComputeDims(m.width, m.height).BodyHeight

	data := ResultsData{
		Query:         m.searchQuery,
		InputView:     inputView,
		InputFocused:  inputFocused,
		Mode:          m.appMode,
		Results:       visible,
		SelectedIndex: pos,
		ProviderNames: providerNames,
		FilterQuery:   m.resultsFilter,
		Filtering:     m.resultsFiltering,
		Genres:        m.previewGenres,
		Rating:        m.previewRating,
		CardHeight:    cardHeight,
		Loading:       m.loading,
		LoadingText:   m.loadingText,
		SpinnerFrame:  m.spinner.View(),
		Width:         width,
		TermWidth:     m.width,
		Height:        height,
		Accent:        accent,
	}

	if m.appMode == provider.ModeLive {
		now := time.Now()
		if m.liveGuideCacheAt.IsZero() || !sameSearchResults(m.liveGuideCacheSource, visible) || now.Sub(m.liveGuideCacheAt) >= time.Minute {
			m.liveGuideCache = service.BuildLiveGuide(visible, -1, now)
			m.liveGuideCacheSource = visible
			m.liveGuideCacheAt = now
		}
		guide := m.liveGuideCache
		guide.SelectedRow = guide.RowForResult(pos)
		data.LiveGuide = &guide
		data.LiveUpdatedAt = m.liveUpdatedAt
		data.LiveSources = m.liveSources
		data.PosterBlock = fixedBlock(
			posterBlock(m.livePoster, m.livePosterUnavailable, m.imgProtocol, kittyLiveImageID, m.imagesEnabled),
			livePosterMaxCols,
			livePosterRows,
		)
		return data
	}

	poster := posterBlock(m.searchPoster, m.searchPosterUnavailable, m.imgProtocol, kittySearchImageID, m.imagesEnabled)
	data.PosterBlock = insetFixedBlock(poster, searchPosterMaxCols, detailsPosterRows(cardHeight), posterInset)
	return data
}

func (m *modelImpl) collectEpisodesData(width, height int, accent lipgloss.AdaptiveColor) EpisodesData {
	seriesTitle := "Episodes"
	if m.selectedSeries != nil && m.selectedSeries.Title != "" {
		seriesTitle = m.selectedSeries.Title
	}

	seasonEpisodes, episodeIndices := m.currentSeasonEpisodes()
	seasons := m.episodeSeasons()
	seasonCount := len(seasons)
	if seasonCount <= 0 {
		seasonCount = 1
	}

	seriesYear, seriesKind := "", ""
	if m.selectedSeries != nil {
		seriesYear, seriesKind = m.selectedSeries.Year, m.selectedSeries.MediaType
	}

	selectedEpTitle := ""
	if m.seasonEpisodeIndex >= 0 && m.seasonEpisodeIndex < len(seasonEpisodes) {
		ep := seasonEpisodes[m.seasonEpisodeIndex]
		num := ep.Episode
		if num == 0 {
			num = m.seasonEpisodeIndex + 1
		}
		title := ep.Title
		if title == "" {
			title = fmt.Sprintf("Episode %d", num)
		}
		selectedEpTitle = fmt.Sprintf("%02d · %s", num, title)
	}

	seriesGenres, seriesRating := m.previewGenres, m.previewRating
	if len(seriesGenres) == 0 || seriesRating == "" {
		_, cachedGenres, cachedRating := m.cachedPreviewDetails()
		if len(seriesGenres) == 0 {
			seriesGenres = cachedGenres
		}
		if seriesRating == "" {
			seriesRating = cachedRating
		}
	}
	if len(seriesGenres) == 0 && m.selectedSeries != nil {
		seriesGenres = m.selectedSeries.Genres
	}

	return EpisodesData{
		SeriesTitle:          seriesTitle,
		Episodes:             m.episodeResults,
		filteredEpisodes:     seasonEpisodes,
		episodeIndices:       episodeIndices,
		episodeListReady:     true,
		HistoryIndex:         m.episodeHistoryIndex(seriesTitle),
		SelectedIndex:        m.seasonEpisodeIndex,
		SeasonCount:          seasonCount,
		ActiveSeason:         m.activeSeason,
		SelectMode:           m.selectMode,
		SelectedIDs:          m.selectedEpisodes,
		FilterQuery:          m.episodeFilter,
		Filtering:            m.episodeFiltering,
		Loading:              m.loading,
		LoadingText:          m.loadingText,
		SpinnerFrame:         m.spinner.View(),
		Width:                width,
		Height:               height,
		Accent:               accent,
		CardHeight:           ComputeDims(m.width, m.height).BodyHeight,
		PosterBlock:          insetFixedBlock(posterBlock(m.searchPoster, m.searchPosterUnavailable, m.imgProtocol, kittySearchImageID, m.imagesEnabled), searchPosterMaxCols, detailsPosterRows(ComputeDims(m.width, m.height).BodyHeight), posterInset),
		SeriesYear:           seriesYear,
		SeriesKind:           seriesKind,
		SeriesRating:         seriesRating,
		SeriesGenres:         seriesGenres,
		TermWidth:            m.width,
		SelectedEpisodeTitle: selectedEpTitle,
	}
}

func (m *modelImpl) episodeHistoryIndex(seriesTitle string) history.EpisodeIndex {
	cache := &m.episodeHistory
	if cache.valid && cache.title == seriesTitle {
		return cache.index
	}
	cache.title = seriesTitle
	cache.index = nil
	if m.historyStore != nil {
		cache.index = history.BuildEpisodeIndex(m.historyStore.All(), seriesTitle)
	}
	cache.valid = true
	return cache.index
}

func (m *modelImpl) invalidateEpisodeHistoryIndex() {
	m.episodeHistory.valid = false
}
func (m *modelImpl) collectChaptersData(width, height int, accent lipgloss.AdaptiveColor) ChaptersData {
	title := "Chapters"
	overview := ""
	var genres []string
	providerName := ""
	if m.selectedSeries != nil {
		if m.selectedSeries.Title != "" {
			title = m.selectedSeries.Title
		}
		overview = m.selectedSeries.Overview
		genres = m.selectedSeries.Genres
		providerName = m.registry.DisplayName(selectedSeriesProvider(m.selectedSeries))
	}

	listH := max(3, height-7)
	m.chapterList.SetSize(max(20, width-4), listH)

	return ChaptersData{
		SeriesTitle:   title,
		Genres:        genres,
		ProviderName:  providerName,
		ChaptersCount: len(m.chapters),
		Overview:      overview,
		ListView:      m.chapterList.View(),
		Width:         width,
		Height:        height,
		Accent:        accent,
		Loading:       m.loading,
	}
}

func (m *modelImpl) collectPreviewData(width, height int, accent lipgloss.AdaptiveColor) PreviewData {
	seriesTitle := "Preview"
	if m.selectedSeries != nil && m.selectedSeries.Title != "" {
		seriesTitle = m.selectedSeries.Title
	} else if m.resolved != nil && m.resolved.SeriesTitle != "" {
		seriesTitle = m.resolved.SeriesTitle
	}

	epInfo := ""
	if m.selectedEpisode != nil && (m.selectedEpisode.Season > 0 || m.selectedEpisode.Episode > 0) {
		epTitle := m.selectedEpisode.Title
		if epTitle == "" {
			epTitle = fmt.Sprintf("Episode %d", m.selectedEpisode.Episode)
		}
		totalStr := ""
		if len(m.episodeResults) > 0 {
			totalStr = fmt.Sprintf("  (%d of %d)", m.selectedEpisodeIndex()+1, len(m.episodeResults))
		}
		metaW := max(20, width-previewPosterMaxCols-posterGutter)
		if m.width < 80 && width < 70 {
			metaW = max(20, width)
		}
		var prefix string
		if m.selectedEpisode.Season > 0 {
			prefix = fmt.Sprintf("S%02d E%02d · ", m.selectedEpisode.Season, m.selectedEpisode.Episode)
		} else {
			prefix = fmt.Sprintf("EP %02d · ", m.selectedEpisode.Episode)
		}
		availTitleW := metaW - lipgloss.Width(prefix) - lipgloss.Width(totalStr)
		if availTitleW > 10 && lipgloss.Width(epTitle) > availTitleW {
			epTitle = truncate(epTitle, availTitleW)
		}
		epInfo = prefix + epTitle + totalStr
	}

	audioText := ""
	audioTrack := ""
	if m.appMode == provider.ModeAnime {
		track := m.filterScope.For(provider.ModeAnime).Track
		audioTrack = trackToAudioMode(track)
		audioText = strings.ToLower(trackLabel(track))
	}

	subtitlesText := ""
	subtitleType := ""
	subtitleProvider := ""
	subLang := ""
	if m.resolved != nil && m.resolved.SelectedSubtitle != nil {
		subLang = lang.Normalize(m.resolved.SelectedSubtitle.Language)
	}
	if subLang == "" {
		subLang = m.subtitleLangUsed
	}
	activeSubPref := m.filterScope.For(m.appMode).Subtitles
	if subLang == "" && m.resolved != nil && len(m.rankedSources) > 0 && activeSubPref.Mode != filter.SubtitleOff {
		subLang = activeSubPref.Language
		if subLang == "" {
			subLang = "en"
		}
	}
	if subLang != "" && subLang != "off" {
		subtitlesText = subLang
		if src, ok := m.selectedPlaybackSource(); ok {
			subtitleType = detectSubtitleType(src, m.resolved, m.rawSubtitles, m.appMode)
			if m.resolved != nil && m.resolved.SubtitlePath() != "" {
				subtitlesText += " ✓"
				if m.resolved.SelectedSubtitle != nil {
					subtitleProvider = m.subtitleProviderName(*m.resolved.SelectedSubtitle)
				}
			} else if subtitleType == "hard subs" {
				// Burned-in captions have no switchable language; echoing the
				// preference here would claim a language the video lacks.
				subtitlesText, subtitleType = "hard subs", ""
			}
		}
	}
	resumePos, completed := m.currentResumeStatus()
	fullBodyHeight := ComputeDims(m.width, m.height).BodyHeight

	poster := insetFixedBlock(
		posterBlock(m.previewPoster, m.previewPosterUnavailable, m.imgProtocol, kittyPreviewImageID, m.imagesEnabled),
		previewPosterMaxCols, posterSlotRows(fullBodyHeight, previewPosterMaxRows), previewPosterInset,
	)

	var sources []provider.MediaSource
	if m.resolved != nil {
		sources = m.resolved.Playback
	}

	overview := m.previewOverview
	genres := m.previewGenres
	rating := m.previewRating
	if overview == "" || len(genres) == 0 || rating == "" {
		cachedOverview, cachedGenres, cachedRating := m.cachedPreviewDetails()
		if overview == "" {
			overview = cachedOverview
		}
		if len(genres) == 0 {
			genres = cachedGenres
		}
		if rating == "" {
			rating = cachedRating
		}
	}
	if overview == "" && m.selectedSeries != nil {
		overview = m.selectedSeries.Overview
	}
	if len(genres) == 0 && m.selectedSeries != nil {
		genres = m.selectedSeries.Genres
	}

	providers := make(map[string]string, len(m.rankedSources))
	for _, scored := range m.rankedSources {
		src := scored.Source
		if _, ok := providers[src.Resolver]; !ok {
			providers[src.Resolver] = m.registry.DisplayName(src.Resolver)
		}
	}
	skipInfo := m.previewSkipInfo
	if src, ok := m.selectedPlaybackSource(); ok {
		if !strings.EqualFold(m.skipProvider, "off") && !strings.EqualFold(m.skipProvider, "none") &&
			src.SkipTimes != nil && src.SkipTimes.HasSegments() {
			skipInfo = strings.TrimSpace(src.SkipTimes.Source)
			if skipInfo == "" {
				skipInfo = m.registry.DisplayName(src.Resolver)
			}
		}
	}

	return PreviewData{
		SeriesTitle:      seriesTitle,
		EpisodeInfo:      epInfo,
		Genres:           genres,
		Rating:           rating,
		Overview:         overview,
		AudioText:        audioText,
		AudioTrack:       audioTrack,
		SubtitlesText:    subtitlesText,
		SubtitleType:     subtitleType,
		SubtitleProvider: subtitleProvider,
		ResumePosition:   resumePos,
		Completed:        completed,
		PosterBlock:      poster,
		Sources:          sources,
		RankedSources:    m.rankedSources,
		ProviderName:     providers,
		SelectedIndex:    m.previewSelectedIndex,
		PlayerName:       m.selectedPlayerName(),
		Autoplay:         m.autoplay,
		SkipInfo:         skipInfo,
		LoadingProviders: m.loadingProviders,
		TotalProviders:   m.totalProviders,
		FailedProvider:   m.failedProviderName,
		SpinnerFrame:     m.spinner.View(),
		Loading:          m.loading,
		Width:            width,
		TermWidth:        m.width,
		Height:           height,
		windowHeight:     fullBodyHeight,
		statusRows:       m.statusRowCount(),
		Accent:           accent,
		Mode:             m.appMode,
	}
}

// detectSubtitleType determines the subtitle kind ("hard subs" or "soft subs")
// for the selected playback source and media context; returns empty string if unknown.
func detectSubtitleType(src provider.MediaSource, resolved *model.ResolvedMedia, rawSubtitles []model.SubtitleTrack, mode provider.ContentType) string {
	if mode != provider.ModeAnime {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(src.SubType)) {
	case provider.SubTypeHard:
		return "hard subs"
	case provider.SubTypeSoft:
		return "soft subs"
	}
	if len(src.Subtitles) > 0 {
		return "soft subs"
	}
	if (resolved != nil && len(resolved.Subtitles) > 0) || len(rawSubtitles) > 0 {
		return "soft subs"
	}
	return ""
}

func (m *modelImpl) subtitleProviderName(track model.SubtitleTrack) string {
	if name := strings.TrimSpace(track.ProviderName); name != "" {
		return name
	}
	resolver := strings.TrimSpace(track.Resolver)
	if resolver != "" {
		if m.registry != nil {
			displayName := m.registry.DisplayName(resolver)
			if displayName != "" && !strings.EqualFold(displayName, resolver) {
				return displayName
			}
			if displayName != "" {
				if len(displayName) > 0 && displayName[0] >= 'a' && displayName[0] <= 'z' {
					return strings.ToUpper(displayName[:1]) + displayName[1:]
				}
				return displayName
			}
		}
		if len(resolver) > 0 && resolver[0] >= 'a' && resolver[0] <= 'z' {
			return strings.ToUpper(resolver[:1]) + resolver[1:]
		}
		return resolver
	}
	return ""
}

func (m *modelImpl) collectHistoryData(width, height int, accent lipgloss.AdaptiveColor) HistoryData {
	finishedTab := m.historyTab == historyTabFinished
	cache := &m.historyCache
	if !cache.valid || !sameHistoryGroups(cache.source, m.historyGroups) ||
		cache.finishedTab != finishedTab || cache.modeFilter != m.historyModeFilter ||
		cache.filter != m.historyFilter {
		continued, finished := splitHistoryGroups(m.historyGroups)
		activeTab := HistoryTabContinue
		activeList := sortGroupsByDateBucket(continued, false)
		if finishedTab {
			activeTab = HistoryTabFinished
			activeList = sortGroupsByDateBucket(finished, true)
		}
		cache.source = m.historyGroups
		cache.finishedTab = finishedTab
		cache.modeFilter = m.historyModeFilter
		cache.filter = m.historyFilter
		cache.valid = true
		cache.activeTab = activeTab
		cache.modeFilters = historyModeFilters(m.historyGroups, activeList)
		cache.activeList = filterHistoryGroups(activeList, m.historyModeFilter)
		cache.activeList = searchHistoryGroups(cache.activeList, m.historyFilter)
		cache.continueCount = len(filterHistoryGroups(continued, m.historyModeFilter))
		cache.finishedCount = len(filterHistoryGroups(finished, m.historyModeFilter))
	}
	activeList := cache.activeList
	poster := ""
	if m.imagesEnabled {
		if m.imgProtocol == termimg.ProtocolKitty && m.historyPosterDrawn && m.historyPoster != "" {
			poster = "\u200b" + strings.Repeat(" ", historyPosterMaxCols-1) + strings.Repeat("\n", historyPosterMaxRows-1)
		} else {
			poster = posterBlock(m.historyPoster, m.historyPosterUnavailable, m.imgProtocol, kittyHistoryImageID, m.imagesEnabled)
		}
	}
	poster = insetFixedBlock(poster, historyPosterMaxCols, posterSlotRows(height, historyPosterMaxRows), posterInset)

	return HistoryData{
		ActiveTab:        cache.activeTab,
		ContinueCount:    cache.continueCount,
		FinishedCount:    cache.finishedCount,
		ModeFilter:       m.historyModeFilter,
		ModeFilters:      cache.modeFilters,
		FilterQuery:      m.historyFilter,
		Filtering:        m.historyFiltering,
		Groups:           activeList,
		SelectedIndex:    m.historySelectedIndex(),
		PosterBlock:      poster,
		ConfirmClearAll:  m.confirmClearHistory,
		ConfirmDeleteOne: m.confirmDelete,
		Width:            width,
		Height:           height,
		Accent:           accent,
	}
}

// addonRows builds readable rows for configured addons using the loaded
// provider's alias when available and the manifest URL host otherwise.
func (m *modelImpl) addonRows() []AddonRow {
	rows := make([]AddonRow, 0, len(m.stremioAddonManifests))
	for _, manifestURL := range m.stremioAddonManifests {
		host := manifestURL
		if parsed, err := url.Parse(strings.TrimSpace(manifestURL)); err == nil && parsed.Host != "" {
			host = parsed.Host
		}
		alias, loaded := "", false
		if m.registry != nil {
			alias, loaded = m.registry.ConfiguredAlias(manifestURL)
		}
		name := alias
		if name == "" {
			name = host
		}
		row := AddonRow{Name: name, Host: host, Loaded: loaded}
		if m.registry != nil {
			if info, ok := m.registry.ConfiguredInfo(manifestURL); ok {
				row.Capabilities = addonCapabilityBadges(info)
				row.ConfigRequired = info.ConfigRequired
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// addonCapabilityBadges renders a compact summary of what an addon provides.
func addonCapabilityBadges(info provider.AddonInfo) string {
	var parts []string
	if info.Catalogs {
		parts = append(parts, "catalogs")
	}
	if info.Streams {
		parts = append(parts, "streams")
	}
	if info.Subtitles {
		parts = append(parts, "subs")
	}
	for _, mode := range info.Modes {
		parts = append(parts, strings.ToLower(string(mode)))
	}
	return strings.Join(parts, " · ")
}

// subtitlePreferenceName renders one mode's subtitle policy for settings.
func subtitlePreferenceName(pref filter.SubtitlePreference) string {
	switch pref.Mode {
	case filter.SubtitleOff:
		return "Off"
	case filter.SubtitlePreferred:
		if code := lang.Normalize(pref.Language); code != "" {
			return lang.Name(code)
		}
	}
	return "Any"
}

func (m *modelImpl) collectSettingsData(width, height int) SettingsData {
	accent := m.currentAccent()

	audioPref := m.filterScope.Defaults.Audio
	var enabledSummary []string
	var allLangNames []string
	enabledMap := make(map[string]bool)
	allLangs := m.availableLanguages()
	for _, l := range allLangs {
		allLangNames = append(allLangNames, l.Display)
		if audioPref.Allows(l.Code) && audioPref.Allows(l.Display) {
			enabledSummary = append(enabledSummary, l.Display)
			enabledMap[l.Display] = true
		}
	}

	audioSummary := "All"
	if len(enabledSummary) == 0 {
		audioSummary = "None"
	} else if len(enabledSummary) < len(allLangs) {
		if len(enabledSummary) <= 3 {
			audioSummary = strings.Join(enabledSummary, " · ")
		} else {
			audioSummary = fmt.Sprintf("%s · %s · %s +%d", enabledSummary[0], enabledSummary[1], enabledSummary[2], len(enabledSummary)-3)
		}
	}

	animeAudio := trackLabel(m.filterScope.For(provider.ModeAnime).Track)
	qualityName := qualitySettingLabel(m.filterScope.For(m.appMode).Quality)

	var downloadQualityName string
	switch m.downloadQuality {
	case downloadQuality4K:
		downloadQualityName = "4K (2160p)"
	case downloadQualityFHD:
		downloadQualityName = "FHD (1080p)"
	case downloadQualityHD:
		downloadQualityName = "HD (720p)"
	case downloadQualitySD:
		downloadQualityName = "SD (480p)"
	default:
		downloadQualityName = "Auto (same as stream)"
	}
	subtitleName := subtitlePreferenceName(m.filterScope.For(m.appMode).Subtitles)
	animeSubtitleName := subtitlePreferenceName(m.filterScope.For(provider.ModeAnime).Subtitles)

	pickerOptions := allLangNames
	pickerEnabled := enabledMap
	pickerIndex := m.audioPickerIndex
	if m.subtitlePickerOpen {
		pickerOptions = nil
		pickerEnabled = make(map[string]bool)
		current := prefsSubtitleCode(m.modePreferences(m.subtitlePickerMode).Subtitles)
		for _, choice := range subtitlePickerOptions() {
			label := "Any"
			if choice != "any" {
				label = lang.Name(choice)
			}
			pickerOptions = append(pickerOptions, label)
			if choice == current || (choice == "any" && current == "") {
				pickerEnabled[label] = true
			}
		}
		pickerIndex = m.subtitlePickerIndex
	}

	priorityRows := m.providerPriorityRows()
	accentName := "Auto (per mode)"
	if m.accentIndex > 0 && m.accentIndex < len(accentPresets) {
		accentName = accentPresets[m.accentIndex].name
	} else if m.customAccentHex != "" {
		accentName = "Custom (" + m.customAccentHex + ")"
	}
	defaultModeName := "Last active"
	curMode := strings.ToLower(strings.TrimSpace(m.defaultMode))
	for _, opt := range m.availableStartupModes() {
		if opt.Key == curMode {
			defaultModeName = opt.Label
			break
		}
	}

	// Build modes rows for Settings > Modes
	var modeRows []ModeRow
	var historyModes []HistoryModeRow
	for _, modeKey := range m.configuredModes {
		kind := model.FromKey(modeKey)
		modeThm := ThemeFor(kind, "Auto")
		label := modeKey
		if s := kind.Spec(); s != nil && s.Label != "" {
			label = s.Label
		}
		avail := m.isModeAvailable(modeKey)
		var unavailNote string
		if !avail {
			if modeKey == string(provider.ModeJellyfin) {
				unavailNote = "set JELLYFIN_URL"
			} else {
				unavailNote = "no provider"
			}
		}
		modeRows = append(modeRows, ModeRow{
			Key:         modeKey,
			Label:       label,
			Enabled:     !m.disabledModes[modeKey],
			Available:   avail,
			UnavailNote: unavailNote,
			Accent:      modeThm.Accent,
		})
		historyModes = append(historyModes, HistoryModeRow{
			Key: modeKey, Label: label,
			Enabled: !m.disableHistory && !m.disabledHistoryModes[modeKey],
		})
	}

	return SettingsData{
		ActiveCategory:        m.settingsCategory,
		FocusedRowIndex:       m.settingsIndex,
		Width:                 width,
		Height:                height,
		Accent:                accent,
		PlayerName:            m.selectedPlayerName(),
		QualityName:           qualityName,
		DownloadQualityName:   downloadQualityName,
		ProviderPriorityOpen:  m.providerPriorityOpen,
		ProviderPriorityIndex: m.providerPriorityIndex,
		ProviderPriorityRows:  priorityRows,
		Autoplay:              m.autoplay,
		VerifyDownloads:       !m.disableDownloadVerification,
		AudioSummary:          audioSummary,
		SubtitleLanguage:      subtitleName,
		AudioPickerOpen:       m.audioPickerOpen,
		SubtitlePickerOpen:    m.subtitlePickerOpen,
		AllLanguages:          pickerOptions,
		EnabledLanguages:      pickerEnabled,
		PickerIndex:           pickerIndex,
		AnimeAudioTrack:       animeAudio,
		AnimeSubtitles:        m.filterScope.For(provider.ModeAnime).Subtitles.Mode != filter.SubtitleOff,
		AnimeSubtitleLanguage: animeSubtitleName,
		SkipSource:            m.skipProvider,
		AutoSkipIntro:         m.autoSkipIntro,
		AutoSkipEnding:        m.autoSkipEnding,
		AutoSkipRecap:         m.skipRecap,
		AutoSkipPreview:       m.skipPreview,
		AniListConnected:      m.anilistClient != nil && m.anilistClient.IsAuthenticated(),
		AniListAuthActive:     m.anilistAuthURL != "",
		AniListAuthURL:        m.anilistAuthURL,
		AuthInputView:         m.authInput.View(),
		TraktConnected:        m.traktClient != nil && m.traktClient.IsAuthenticated(),
		TraktAuthActive:       m.traktAuthActive,
		TraktUserCode:         m.traktUserCode,
		TraktVerifyURL:        m.traktVerifyURL,
		StartupSync:           m.startupSync,
		DiscordPresence:       m.discordPresence,
		LoadingText:           m.loadingText,
		SpinnerFrame:          m.spinner.View(),
		PosterArtwork:         m.imagesEnabled,
		AccentName:            accentName,
		Transitions:           m.transitions,
		StartupSearchActive:   m.startupSearchActive,
		AutoUpdate:            m.autoUpdate,
		DefaultModeName:       defaultModeName,
		ModesRows:             modeRows,
		HistoryDisabled:       !m.historyAllModesEnabled(),
		HistoryModes:          historyModes,
		ProviderRows:          m.providerRows(),
		StremioAddonManifests: append([]string(nil), m.stremioAddonManifests...),
		AddonRows:             m.addonRows(),
		AddonInputOpen:        m.addonInputOpen,
		AddonInputView:        m.addonInput.View(),
		AddonTesting:          m.addonTesting,
	}
}

func (m *modelImpl) collectDownloadsData(width, height int, accent lipgloss.AdaptiveColor) DownloadsData {
	var active []ActiveDownload

	qualityName := downloadQualityLabel(m.effectiveDownloadQuality())

	if m.batchInProgress && m.batchTotal > 0 {
		seriesTitle := "Batch Download"
		if m.selectedSeries != nil && m.selectedSeries.Title != "" {
			seriesTitle = m.selectedSeries.Title
		}

		currentTitle := fmt.Sprintf("%s (Ep %d/%d)", seriesTitle, m.batchCurrent, m.batchTotal)
		if m.batchCurrent > 0 && m.batchCurrent <= len(m.batchEpisodes) {
			ep := m.batchEpisodes[m.batchCurrent-1]
			if ep.Title != "" {
				currentTitle = fmt.Sprintf("%s — %s (%d/%d)", seriesTitle, ep.Title, m.batchCurrent, m.batchTotal)
			}
		} else if m.batchActiveTitle != "" {
			currentTitle = fmt.Sprintf("%s — %s (%d/%d)", seriesTitle, m.batchActiveTitle, m.batchCurrent, m.batchTotal)
		}

		active = append(active, ActiveDownload{
			Title:      currentTitle,
			Quality:    qualityName,
			Progress:   m.batchEpisodeProgress,
			Speed:      m.downloadSpeed,
			ETA:        m.downloadETA,
			Downloaded: m.downloadDownloaded,
			TotalSize:  m.downloadTotalSize,
			Queued:     false,
			Paused:     m.downloadPaused,
		})

		for i := m.batchCurrent + 1; i <= m.batchTotal; i++ {
			queuedTitle := fmt.Sprintf("%s (Ep %d/%d)", seriesTitle, i, m.batchTotal)
			if i > 0 && i <= len(m.batchEpisodes) {
				ep := m.batchEpisodes[i-1]
				if ep.Title != "" {
					queuedTitle = fmt.Sprintf("%s — %s (%d/%d)", seriesTitle, ep.Title, i, m.batchTotal)
				}
			}
			active = append(active, ActiveDownload{
				Title:   queuedTitle,
				Quality: qualityName,
				Queued:  true,
			})
		}
	} else if (m.cancelDownload != nil || m.downloadOpID != 0 || (m.downloadPaused && m.pendingDownload != nil)) && !m.batchInProgress {
		title := "Download"
		if m.downloadTitle != "" {
			title = m.downloadTitle
		} else if m.pendingDownload != nil {
			title = m.pendingDownload.Episode.Title
			if title == "" {
				title = m.pendingDownload.Series.Title
			}
		} else if m.resolved != nil && m.resolved.SeriesTitle != "" {
			title = m.resolved.DisplayTitle()
		}
		actualQuality := qualityName
		if label := m.manualDownloadQualityLabel(); label != "" {
			actualQuality = label
		}

		active = append(active, ActiveDownload{
			Title:      title,
			Quality:    actualQuality,
			Progress:   m.downloadProgress / 100.0,
			Speed:      m.downloadSpeed,
			ETA:        m.downloadETA,
			Downloaded: m.downloadDownloaded,
			TotalSize:  m.downloadTotalSize,
			Queued:     false,
			Paused:     m.downloadPaused,
		})
	}

	active = append(active, m.activeDownloads...)

	var done []DoneDownload
	seenDone := make(map[string]bool)

	diskDone := m.completedDownloads()

	diskPathMap := make(map[string]string, len(diskDone))
	for _, cd := range diskDone {
		diskPathMap[cd.Title] = cd.Path
	}

	for _, d := range m.doneDownloads {
		if m.dismissedDoneDownloads[d.Title] {
			continue
		}
		if d.Path == "" {
			if p, ok := diskPathMap[d.Title]; ok {
				d.Path = p
			}
		}
		done = append(done, d)
		seenDone[d.Title] = true
	}

	for _, cd := range diskDone {
		if m.dismissedDoneDownloads[cd.Title] || seenDone[cd.Title] {
			continue
		}
		done = append(done, DoneDownload{
			Title:   cd.Title,
			Quality: "-",
			Size:    cd.Size,
			Path:    cd.Path,
		})
		seenDone[cd.Title] = true
	}

	return DownloadsData{
		Active:        active,
		Done:          done,
		SelectedIndex: m.downloadsIndex,
		Width:         width,
		Height:        height,
		Accent:        accent,
	}
}
