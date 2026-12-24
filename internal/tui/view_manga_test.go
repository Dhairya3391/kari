package tui

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/bubbles/list"

	"kari/internal/history"
	"kari/internal/model"
	"kari/internal/provider"
	"kari/internal/service"
)

// mangaTestModel builds a minimal model for chapter/reader render tests.
func mangaTestModel() *modelImpl {
	return &modelImpl{
		registry:       &provider.Registry{},
		width:          100,
		height:         30,
		chapterList:    list.New(nil, list.NewDefaultDelegate(), 80, 16),
		readerRender:   make(map[int]string),
		readerInFlight: make(map[int]bool),
	}
}

func TestMangaSourceChoicesSurviveChapterNavigation(t *testing.T) {
	primary := provider.SearchResult{
		Title: "One Piece", Provider: "provider-a",
		SourceOptions: []provider.SearchResult{
			{Title: "One Piece", Provider: "provider-a"},
			{Title: "One Piece", Provider: "provider-b"},
		},
	}
	m := mangaTestModel()
	m.seriesResults = []provider.SearchResult{primary}
	m.selectedSeries = &m.seriesResults[0]
	m.activeView = viewMangaSources

	if _, cmd := m.selectMangaSource(1); cmd == nil {
		t.Fatal("selecting a source should start chapter loading")
	}
	if m.activeView != viewChapters {
		t.Fatalf("active view = %q, want chapters", m.activeView)
	}
	if got := len(m.selectedSeries.SourceOptions); got != 2 {
		t.Fatalf("selected series has %d source options, want 2 after opening chapters", got)
	}

	m.goBackOne()
	if m.activeView != viewMangaSources {
		t.Fatalf("back view = %q, want manga sources", m.activeView)
	}
	if got := len(m.selectedSeries.SourceOptions); got != 2 {
		t.Fatalf("source picker has %d rows after backing out, want 2", got)
	}
}

// TestChaptersScreenLoading pins the pending state: with a load in flight
// and no rows yet, the body must not flash a "no chapters" verdict.
func TestChaptersScreenLoading(t *testing.T) {
	out := RenderChaptersScreen(ChaptersData{
		SeriesTitle:   "Classroom of the Elite: Year 2",
		ProviderName:  "AniDream",
		ChaptersCount: 0,
		Loading:       true,
	})
	if strings.Contains(out, "No chapters available.") {
		t.Errorf("loading chapters screen must not render the empty verdict:\n%s", out)
	}
}

// TestChaptersScreenOrdering pins the stacked layout: title first,
// chapter rows before the Story synopsis.
func TestChaptersScreenOrdering(t *testing.T) {
	m := mangaTestModel()
	m.selectedSeries = &provider.SearchResult{
		Title: "Kingdom", Provider: "mangadex",
		Overview: "Historical epic.",
		Genres:   []string{"Historical", "Action"},
	}
	m.chapters = []provider.MangaChapter{
		{ID: "c1", Number: "1", Title: "Start"},
		{ID: "c2", Number: "2", Title: "Next"},
	}
	m.chapterList.SetItems(chaptersToItems(m.chapters, history.Entry{}))

	out := RenderChaptersScreen(m.collectChaptersData(100, 24, ResolveAccent(model.KindManga, "Auto")))
	titleIdx := strings.Index(out, "Kingdom")
	chIdx := strings.Index(out, "Ch 1")
	storyIdx := strings.Index(out, "Story")
	if titleIdx < 0 || chIdx < 0 || storyIdx < 0 {
		t.Fatalf("missing sections:\n%s", out)
	}
	if titleIdx >= chIdx || chIdx >= storyIdx {
		t.Errorf("wrong section order: title=%d chapters=%d story=%d", titleIdx, chIdx, storyIdx)
	}
	if strings.Contains(out, "\x1b_G") || strings.Contains(out, "\x1bP0;1q") {
		t.Error("chapters screen must not contain image escapes")
	}
}

// TestReaderFullscreenLines pins the fullscreen contract: exactly
// m.height lines, all chrome on opaque black.
func TestReaderFullscreenLines(t *testing.T) {
	m := mangaTestModel()
	m.selectedSeries = &provider.SearchResult{Title: "Kingdom"}
	m.selectedChapter = &provider.MangaChapter{Number: "1", Title: "Start"}
	m.pages = []provider.MangaPage{{URL: "https://cdn.example/p1.jpg"}}

	out := m.renderReaderFullscreen()
	if got := strings.Count(out, "\n") + 1; got != m.height {
		t.Errorf("reader = %d lines, want %d", got, m.height)
	}
	if !strings.Contains(out, "Page 1/1") {
		t.Error("reader footer missing page indicator")
	}
	if !strings.Contains(out, "esc back") {
		t.Error("reader footer missing controls hint")
	}
}

// TestReaderFullscreenPageLines pins the page box: a cached render with
// exactly boxH lines keeps the total at m.height.
func TestReaderFullscreenPageLines(t *testing.T) {
	m := mangaTestModel()
	m.selectedSeries = &provider.SearchResult{Title: "Kingdom"}
	m.selectedChapter = &provider.MangaChapter{Number: "1"}
	m.pages = []provider.MangaPage{{URL: "u"}}
	boxH := m.height - readerChromeRows
	lines := make([]string, boxH)
	for i := range lines {
		lines[i] = strings.Repeat("x", m.width)
	}
	m.readerRender[0] = strings.Join(lines, "\n")

	out := m.renderReaderFullscreen()
	if got := strings.Count(out, "\n") + 1; got != m.height {
		t.Errorf("reader with page = %d lines, want %d", got, m.height)
	}
}

// TestSaveMangaProgressRoundtrip pins the history mapping: one entry
// per series keyed by title, chapter number and page in the v2 manga
// fields, legacy mirrors for older readers, and the AniList id kept
// across page turns so scrobbles stay id-based.
func TestSaveMangaProgressRoundtrip(t *testing.T) {
	store, err := history.NewStore(filepath.Join(t.TempDir(), "history.json"))
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	defer store.Close()
	const anilistID = 12345
	key := history.EntryKey{Title: "One Piece", Mode: "manga", MediaType: "manga"}
	if err := store.Upsert(history.Entry{
		Key:       key,
		Title:     "One Piece",
		Mode:      string(provider.ModeManga),
		MediaType: provider.MediaTypeManga,
		AniListID: anilistID,
	}); err != nil {
		t.Fatalf("seed history entry: %v", err)
	}

	m := mangaTestModel()
	m.historyStore = store
	m.selectedSeries = &provider.SearchResult{Title: "One Piece", Provider: "weebcentral"}
	m.selectedChapter = &provider.MangaChapter{ID: "c5", Number: "5", Provider: "weebcentral"}

	m.saveMangaProgress(7, 24)

	entry, ok := store.Get(key)
	if !ok {
		t.Fatalf("no history entry recorded")
	}
	if entry.EpisodeTitle != "5" || entry.PositionSecs != 7 || entry.DurationSecs != 24 {
		t.Errorf("entry = %+v, want chapter 5 page 7/24", entry)
	}
	if entry.MangaChapter != "5" || entry.MangaPage != 7 || entry.MangaPages != 24 {
		t.Errorf("v2 manga fields = %+v, want chapter 5 page 7/24", entry)
	}
	if entry.AniListID != anilistID {
		t.Errorf("AniListID = %d, want %d", entry.AniListID, anilistID)
	}
	if entry.Mode != string(provider.ModeManga) || entry.MediaType != provider.MediaTypeManga {
		t.Errorf("entry typing = %+v", entry)
	}
}

// TestGotoReaderPageCachedLastPageRecordsProgress pins the prefetch path:
// a cached page is shown without a new render message, so navigation
// itself must record the page and run the last-page completion hook.
func TestGotoReaderPageCachedLastPageRecordsProgress(t *testing.T) {
	store, err := history.NewStore(filepath.Join(t.TempDir(), "history.json"))
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	defer store.Close()

	m := mangaTestModel()
	m.imagesEnabled = true
	m.historyStore = store
	m.selectedSeries = &provider.SearchResult{Title: "One Piece", Provider: "weebcentral"}
	m.selectedChapter = &provider.MangaChapter{ID: "c5", Number: "5", Provider: "weebcentral"}
	m.pages = []provider.MangaPage{{URL: "p1"}, {URL: "p2"}, {URL: "p3"}}
	m.readerCols, m.readerRows = m.readerDims()
	last := len(m.pages) - 1
	m.readerRender[last] = "cached"

	if cmd := m.gotoReaderPage(last); cmd != nil {
		t.Fatalf("cached page should not schedule a render command")
	}
	entry, ok := store.Get(history.EntryKey{Title: "One Piece", Mode: "manga", MediaType: "manga"})
	if !ok {
		t.Fatalf("no history entry recorded")
	}
	if entry.MangaPage != len(m.pages) || entry.MangaPages != len(m.pages) {
		t.Errorf("page = %d/%d, want %d/%d", entry.MangaPage, entry.MangaPages, len(m.pages), len(m.pages))
	}
}

// readerTestModel builds a model on a chapter with n pages ready to read.
func readerTestModel(n int) *modelImpl {
	m := mangaTestModel()
	m.imagesEnabled = true
	m.selectedSeries = &provider.SearchResult{Title: "T", Provider: "stub"}
	m.selectedChapter = &provider.MangaChapter{Number: "1"}
	m.pages = make([]provider.MangaPage, n)
	for i := range m.pages {
		m.pages[i] = provider.MangaPage{URL: "u"}
	}
	m.readerCols, m.readerRows = m.readerDims()
	m.readerOpID = m.newOpID()
	return m
}

// TestGotoReaderPageSkipsInFlight pins dedupe: re-entering a page whose
// renders have not landed must not schedule duplicate commands, and
// flipping forward only schedules the newly exposed page.
func TestGotoReaderPageSkipsInFlight(t *testing.T) {
	m := readerTestModel(10)
	if cmd := m.gotoReaderPage(0); cmd == nil {
		t.Fatal("initial page should schedule renders")
	}
	for i := 0; i <= readerPrefetch; i++ {
		if !m.readerInFlight[i] {
			t.Errorf("page %d should be marked in flight", i)
		}
	}
	if len(m.readerInFlight) != readerPrefetch+1 {
		t.Fatalf("in-flight = %v, want pages 0..%d", m.readerInFlight, readerPrefetch)
	}
	if cmd := m.gotoReaderPage(0); cmd != nil {
		t.Fatal("re-entering the same page must not duplicate in-flight renders")
	}
	if cmd := m.gotoReaderPage(1); cmd == nil {
		t.Fatal("flipping forward should schedule the newly exposed page")
	}
	if len(m.readerInFlight) != readerPrefetch+2 {
		t.Fatalf("in-flight = %v, want the new page added once", m.readerInFlight)
	}
}

// TestOnReaderPageEvictsOutsideWindow pins the bounded reader cache:
// pages behind the current page-1 or ahead of the prefetch window are
// dropped, and in-flight marks clear on every result.
func TestOnReaderPageEvictsOutsideWindow(t *testing.T) {
	m := readerTestModel(10)
	m.readerPage = 3
	m.readerRender[1] = "old"
	m.readerInFlight[3], m.readerInFlight[4], m.readerInFlight[9] = true, true, true

	if _, _ = m.onReaderPage(readerPageMsg{
		opID: m.readerOpID, chapter: m.chapterIndex, index: 4,
		cols: m.readerCols, rows: m.readerRows, render: "p4",
	}); m.readerRender[4] != "p4" {
		t.Error("in-window page should be cached")
	}
	if m.readerInFlight[4] {
		t.Error("landed page should leave in-flight set")
	}
	if _, ok := m.readerRender[1]; ok {
		t.Error("page behind the window should be evicted")
	}

	for _, idx := range []int{0, 9} {
		m.readerInFlight[idx] = true
		_, _ = m.onReaderPage(readerPageMsg{
			opID: m.readerOpID, chapter: m.chapterIndex, index: idx,
			cols: m.readerCols, rows: m.readerRows, render: "stale",
		})
		if _, ok := m.readerRender[idx]; ok {
			t.Errorf("out-of-window page %d should not be retained", idx)
		}
		if m.readerInFlight[idx] {
			t.Errorf("out-of-window page %d should leave in-flight set", idx)
		}
	}
}

// TestOnFallbackDoneResetsReaderState pins the cross-source switch: new
// pages and a possibly different chapter index must not let stale in-flight
// marks or old-source renders from the previous page set block rendering.
func TestOnFallbackDoneResetsReaderState(t *testing.T) {
	m := readerTestModel(4)
	m.pagesOpID = 7
	m.chapterIndex = 0
	oldOpID := m.readerOpID
	m.readerRender[1] = "old-source"
	m.readerInFlight[2], m.readerInFlight[3] = true, true

	_, cmd := m.onFallbackDone(fallbackDoneMsg{
		opID: 7,
		readable: service.ReadableChapter{
			Series: provider.SearchResult{Title: "T", Provider: "other"},
			Chapters: []provider.MangaChapter{
				{Number: "1"}, {Number: "2"},
			},
			Index: 1,
			Pages: make([]provider.MangaPage, 3),
		},
	})
	if cmd == nil {
		t.Fatal("fallback should schedule reader renders")
	}
	if m.chapterIndex != 1 {
		t.Fatalf("chapterIndex = %d, want 1", m.chapterIndex)
	}
	if m.readerOpID == oldOpID {
		t.Error("fallback should bump readerOpID to discard old-source renders")
	}
	if _, ok := m.readerRender[1]; ok {
		t.Error("fallback should drop the old page cache")
	}
	for i := 0; i <= readerPrefetch && i < len(m.pages); i++ {
		if !m.readerInFlight[i] {
			t.Errorf("page %d should be scheduled after fallback", i)
		}
	}
	if len(m.readerInFlight) != readerPrefetch+1 {
		t.Fatalf("in-flight = %v, want exactly pages 0..%d", m.readerInFlight, readerPrefetch)
	}
}

// TestClearReaderResetsInFlight pins the chapter/view reset: a stale
// in-flight mark must never block rendering in a later chapter.
func TestClearReaderResetsInFlight(t *testing.T) {
	m := readerTestModel(5)
	_ = m.gotoReaderPage(0)
	if len(m.readerInFlight) == 0 {
		t.Fatal("expected pages in flight after gotoReaderPage")
	}
	m.clearReader()
	if len(m.readerInFlight) != 0 || len(m.readerRender) != 0 {
		t.Errorf("clearReader left state: inFlight=%v render=%v", m.readerInFlight, m.readerRender)
	}
}

// TestSaveMangaProgressNilStore pins the fire-and-forget contract: no
// history store, no panic, no-op.
func TestSaveMangaProgressNilStore(t *testing.T) {
	m := mangaTestModel()
	m.selectedSeries = &provider.SearchResult{Title: "T"}
	m.selectedChapter = &provider.MangaChapter{Number: "1"}
	m.saveMangaProgress(1, 10)
}

// TestHistoryEntryTagManga pins the "Ch N" tag shown beside manga
// history rows.
func TestHistoryEntryTagManga(t *testing.T) {
	entry := history.Entry{Mode: string(provider.ModeManga), EpisodeTitle: "1191"}
	if got := historyEntryTag(entry); got != "Ch 1191" {
		t.Errorf("tag = %q, want Ch 1191", got)
	}
}

// TestHistoryMangaResumeText pins the history row copy: page counts,
// never durations, for manga entries.
func TestHistoryMangaResumeText(t *testing.T) {
	groups := history.BuildGroups([]history.Entry{{
		Key:          history.EntryKey{Title: "One Piece", Mode: "manga", MediaType: "manga"},
		Title:        "One Piece",
		EpisodeTitle: "1191",
		PositionSecs: 5,
		DurationSecs: 24,
		Mode:         "manga",
		MediaType:    "manga",
		WatchedAt:    time.Now(),
	}})
	items := historyTabItems(groups, false)
	if len(items) != 1 {
		t.Fatalf("got %d items, want 1 row", len(items))
	}
	row, _ := items[0].(rowItem)
	if !strings.Contains(row.desc, "p5/24") || !strings.Contains(row.desc, "Ch 1191") {
		t.Errorf("row desc = %q, want page resume + chapter tag", row.desc)
	}
	if !strings.Contains(row.title, "One Piece") {
		t.Errorf("row title = %q", row.title)
	}
}

// TestMangaChapterIndex pins resume matching by catalog number,
// including fractional chapters and the empty-number miss.
func TestMangaChapterIndex(t *testing.T) {
	chapters := []provider.MangaChapter{{Number: "1"}, {Number: "12.5"}, {Number: ""}}
	if idx, ok := mangaChapterIndex(chapters, "12.5"); !ok || idx != 1 {
		t.Errorf("fractional match = %d, %v", idx, ok)
	}
	if _, ok := mangaChapterIndex(chapters, ""); ok {
		t.Errorf("empty number must not match")
	}
	if _, ok := mangaChapterIndex(chapters, "999"); ok {
		t.Errorf("missing number must not match")
	}
}

// TestMangaScrobbleChapter pins AniList's whole-chapter progress mapping:
// fractional chapters floor, whitespace is tolerated, and specials or
// non-positive numbers are skipped rather than guessed.
func TestMangaScrobbleChapter(t *testing.T) {
	tests := []struct {
		number string
		want   int
		ok     bool
	}{
		{"351", 351, true},
		{"12.5", 12, true},
		{"12.9", 12, true},
		{" 7 ", 7, true},
		{"0", 0, false},
		{"0.5", 0, false},
		{"-3", 0, false},
		{"12a", 0, false},
		{"", 0, false},
	}
	for _, tt := range tests {
		got, ok := mangaScrobbleChapter(tt.number)
		if got != tt.want || ok != tt.ok {
			t.Errorf("mangaScrobbleChapter(%q) = %d, %v; want %d, %v", tt.number, got, ok, tt.want, tt.ok)
		}
	}
}

// TestChaptersToItemsResumeMarkers pins the read-through watermark:
// numeric chapters before the saved chapter read as finished, the saved
// chapter shows page progress, and later chapters stay blank.
func TestChaptersToItemsResumeMarkers(t *testing.T) {
	items := chaptersToItems([]provider.MangaChapter{
		{ID: "c1", Number: "349"},
		{ID: "c2", Number: "350"},
		{ID: "c3", Number: "351"},
		{ID: "c4", Number: "352"},
	}, history.Entry{
		Mode:         string(provider.ModeManga),
		MediaType:    provider.MediaTypeManga,
		MangaChapter: "351",
		MangaPage:    5,
		MangaPages:   19,
	})

	want := []string{"[  ✓ ] ", "[  ✓ ] ", "[ 5/19] ", "[    ] "}
	for i, item := range items {
		title := item.(rowItem).title
		if !strings.Contains(title, want[i]) {
			t.Errorf("row %d title = %q, want marker %q", i, title, want[i])
		}
	}
}

// TestOnChaptersDoneConsumesResume pins the resume jump: with a stashed
// target the listing opens the saved chapter and preserves the page
// for onPagesDone, then clears the stash.
func TestOnChaptersDoneConsumesResume(t *testing.T) {
	m := mangaTestModel()
	m.chaptersOpID = 7
	m.pendingMangaResume = &mangaResume{number: "2", page: 3}
	m.selectedSeries = &provider.SearchResult{Title: "T", Provider: "stub"}

	_, _ = m.onChaptersDone(chaptersDoneMsg{
		opID: 7,
		results: []provider.MangaChapter{
			{ID: "c1", Number: "1"},
			{ID: "c2", Number: "2"},
		},
	})

	if m.selectedChapter == nil || m.selectedChapter.Number != "2" {
		t.Fatalf("selected = %+v, want chapter 2", m.selectedChapter)
	}
	if m.readerResumePage != 2 {
		t.Errorf("resume page = %d, want 2 (page 3, 0-based)", m.readerResumePage)
	}
	if m.pendingMangaResume != nil {
		t.Errorf("stash must clear after consuming")
	}
}

// TestResumeMangaSeriesDuringHistorySearch pins the history-resume
// continuation contract: the chapter fetch must start while the history
// search still owns the loading state, not be refused by guardLoad.
func TestResumeMangaSeriesDuringHistorySearch(t *testing.T) {
	m := mangaTestModel()
	m.loading = true
	m.loadingText = "Finding Blue Lock..."

	_, cmd := m.resumeMangaSeries(history.Entry{
		Title:        "Blue Lock",
		EpisodeTitle: "351",
		PositionSecs: 1,
		Mode:         string(provider.ModeManga),
		MediaType:    provider.MediaTypeManga,
	}, provider.SearchResult{Title: "Blue Lock", Provider: "weebcentral"})

	if cmd == nil {
		t.Fatal("resumeMangaSeries returned no command; chapter fetch was blocked")
	}
	if m.loadingText != "Loading chapters..." {
		t.Errorf("loadingText = %q, want Loading chapters...", m.loadingText)
	}
	if m.pendingMangaResume == nil || m.pendingMangaResume.number != "351" || m.pendingMangaResume.page != 1 {
		t.Errorf("pendingMangaResume = %+v, want chapter 351 page 1", m.pendingMangaResume)
	}
}

func TestSelectChapter_FilteredIndexRegression(t *testing.T) {
	m := mangaTestModel()
	m.chapters = []provider.MangaChapter{
		{ID: "ch-1", Number: "1", Title: "First"},
		{ID: "ch-2", Number: "2", Title: "Second"},
		{ID: "ch-3", Number: "3", Title: "Third"},
	}
	m.chapterList.SetItems(chaptersToItems(m.chapters, history.Entry{}))

	// Simulate user filtering for "Third": list contains only the filtered rowItem
	items := []list.Item{
		rowItem{index: 2, title: "Ch 3 — Third", key: "ch-3"},
	}
	m.chapterList.SetItems(items)
	m.chapterList.Select(0)

	idx := m.selectedChapterIndex()
	if idx != 2 {
		t.Fatalf("selectedChapterIndex() = %d, want 2 (mapped from rowItem.index)", idx)
	}

	_, _ = m.selectChapter(idx)
	if m.selectedChapter == nil || m.selectedChapter.ID != "ch-3" {
		t.Errorf("expected selectedChapter ch-3, got %+v", m.selectedChapter)
	}
}
