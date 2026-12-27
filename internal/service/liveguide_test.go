package service

import (
	"testing"
	"time"

	"kari/internal/provider"
)

func TestBuildLiveGuideSectionsAndCategories(t *testing.T) {
	now := time.Date(2026, time.June, 15, 20, 0, 0, 0, time.Local)
	results := []provider.SearchResult{
		{Title: "News", Group: "News", Live: true},
		{Title: "Sports", Group: "Sports", Live: true},
		{Title: "More news", Group: "News", Live: true},
		{Title: "Kickoff", Group: "Soccer", StartsAt: now.Add(30 * time.Minute)},
		{Title: "ESPN", Group: "Channel"},
		{Title: "CNN", Group: "Channel"},
	}

	guide := BuildLiveGuide(results, 1, now)
	if guide.Total != len(results) {
		t.Fatalf("Total = %d, want %d", guide.Total, len(results))
	}
	if guide.Counts.Now != 3 || guide.Counts.Upcoming != 1 || guide.Counts.Channels != 2 {
		t.Fatalf("Counts = %+v, want now=3 upcoming=1 channels=2", guide.Counts)
	}
	if len(guide.Sections) != 3 {
		t.Fatalf("Sections = %d, want 3", len(guide.Sections))
	}
	if got := guide.Sections[0]; got.Kind != LiveSectionNow || got.Start != 0 || got.Title != "Live now" {
		t.Errorf("first section = %+v", got)
	}
	if got := guide.Sections[2]; got.Kind != LiveSectionChannels || got.Start != 4 {
		t.Errorf("channels section = %+v", got)
	}
	if guide.SelectedRow < 0 || guide.Rows[guide.SelectedRow].Index != 1 {
		t.Fatalf("SelectedRow = %d, want the row for result 1", guide.SelectedRow)
	}
	for resultIndex, rowIndex := range []int{0, 1, 2, 3, 5, 6} {
		if got := guide.RowForResult(resultIndex); got != rowIndex {
			t.Errorf("RowForResult(%d) = %d, want %d", resultIndex, got, rowIndex)
		}
	}
	if got := guide.RowForResult(len(results)); got != -1 {
		t.Errorf("RowForResult(out of range) = %d, want -1", got)
	}

	var categories []string
	for _, row := range guide.Rows {
		if row.Kind == LiveRowCategory {
			categories = append(categories, row.Label)
			if row.Count < 1 {
				t.Errorf("category %q has count %d", row.Label, row.Count)
			}
		}
	}
	// Only the two-row channel run earns a subheading; lone events do not.
	want := []string{"Other channels"}
	if len(categories) != len(want) {
		t.Fatalf("categories = %v, want %v", categories, want)
	}
	for i := range want {
		if categories[i] != want[i] {
			t.Errorf("category %d = %q, want %q", i, categories[i], want[i])
		}
	}
}

func TestBuildLiveGuideHonorsDeclaredEndTime(t *testing.T) {
	now := time.Date(2026, time.June, 15, 20, 0, 0, 0, time.Local)
	results := []provider.SearchResult{
		{
			Title:    "Long cricket match",
			Group:    "Cricket",
			Live:     true,
			StartsAt: now.Add(-6 * time.Hour),
			EndsAt:   now.Add(time.Hour),
		},
		{
			Title:    "Finished match",
			Group:    "Cricket",
			StartsAt: now.Add(-6 * time.Hour),
			EndsAt:   now.Add(-time.Hour),
		},
	}
	SortLiveResults(results, now)
	guide := BuildLiveGuide(results, 0, now)
	if guide.Counts.Now != 1 || guide.Counts.Upcoming != 1 {
		t.Fatalf("Counts = %+v, want now=1 upcoming=1", guide.Counts)
	}
	if results[0].Title != "Long cricket match" {
		t.Fatalf("airing event not first: %+v", results[0])
	}
	if got := guide.Sections[0]; got.Kind != LiveSectionNow || got.Count != 1 {
		t.Errorf("first section = %+v", got)
	}
}

func TestLiveTimeAndElapsedLabels(t *testing.T) {
	now := time.Date(2026, time.June, 15, 20, 0, 0, 0, time.Local)
	tests := []struct {
		name    string
		result  provider.SearchResult
		label   string
		elapsed string
	}{
		{
			name:   "channel",
			result: provider.SearchResult{Group: "Channel"},
			label:  "24/7",
		},
		{
			name:    "live event",
			result:  provider.SearchResult{Live: true, StartsAt: now.Add(-90 * time.Minute)},
			label:   "LIVE",
			elapsed: "1h30m",
		},
		{
			name:   "upcoming event",
			result: provider.SearchResult{StartsAt: now.Add(90 * time.Minute)},
			label:  "21:30",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := LiveTimeLabel(tt.result, now); got != tt.label {
				t.Errorf("label = %q, want %q", got, tt.label)
			}
			if got := LiveElapsedLabel(tt.result, now); got != tt.elapsed {
				t.Errorf("elapsed = %q, want %q", got, tt.elapsed)
			}
		})
	}
}

func TestLiveUpNext(t *testing.T) {
	now := time.Date(2026, time.June, 15, 20, 0, 0, 0, time.Local)
	results := []provider.SearchResult{
		{Title: "Now", Live: true},
		{Title: "Later", StartsAt: now.Add(time.Hour)},
	}
	stamp, title := LiveUpNext(results, 0, now)
	if stamp != "21:00" || title != "Later" {
		t.Fatalf("up next = %q %q, want 21:00 Later", stamp, title)
	}
	if stamp, title := LiveUpNext(results, 1, now); stamp != "" || title != "" {
		t.Fatalf("up next at end = %q %q, want empty", stamp, title)
	}
}

func TestSortLiveResultsKeepsCategoriesContiguous(t *testing.T) {
	now := time.Date(2026, time.June, 15, 20, 0, 0, 0, time.Local)
	results := []provider.SearchResult{
		{Title: "Soccer A", Group: "Soccer", Live: true, StartsAt: now.Add(-2 * time.Hour)},
		{Title: "Darts A", Group: "Darts", Live: true, StartsAt: now.Add(-90 * time.Minute)},
		{Title: "Soccer B", Group: "Soccer", Live: true, StartsAt: now.Add(-time.Hour)},
		{Title: "Darts B", Group: "Darts", Live: true, StartsAt: now.Add(-30 * time.Minute)},
	}
	SortLiveResults(results, now)

	guide := BuildLiveGuide(results, 0, now)
	seen := make(map[string]bool)
	for _, row := range guide.Rows {
		if row.Kind != LiveRowCategory {
			continue
		}
		if seen[row.Label] {
			t.Errorf("category %q repeated in guide: %+v", row.Label, guide.Rows)
		}
		seen[row.Label] = true
	}
	want := []string{"Darts A", "Darts B", "Soccer A", "Soccer B"}
	for i, title := range want {
		if results[i].Title != title {
			t.Fatalf("sorted order = %q, %q, %q, %q; want %v", results[0].Title, results[1].Title, results[2].Title, results[3].Title, want)
		}
	}
}
