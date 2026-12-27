package sportzx

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"kari/internal/provider"
)

// jsonUnmarshalForTest decodes JSON into dst for codec tests.
func jsonUnmarshalForTest(data string, dst any) error {
	return json.Unmarshal([]byte(data), dst)
}

// envelopeJSON marshals plain into SportzX's encrypted envelope using V4,
// matching the scheme events.json uses live.
func envelopeJSON(t *testing.T, plain any) []byte {
	t.Helper()
	raw, err := json.Marshal(plain)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	out, err := json.Marshal(envelope{Data: encodeV4(t, raw)})
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	return out
}

// envelopeV3JSON marshals plain into a V3 encrypted envelope, matching the
// scheme cats/sports.json uses live.
func envelopeV3JSON(t *testing.T, plain any) []byte {
	t.Helper()
	raw, err := json.Marshal(plain)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	out, err := json.Marshal(envelope{Data: encodeV3(t, raw)})
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	return out
}

// testEvents builds a live event and a past event relative to now.
func testEvents(now time.Time) []event {
	return []event{
		{
			ID:    "50004",
			Title: "UFC",
			Cat:   "UFC",
			EventInfo: eventInfo{
				TeamA:     "C. Oliveira",
				TeamB:     "D. Lopes",
				EventName: "UFC 335: Oliveira vs Lopes",
				StartTime: now.Add(-time.Hour).UTC().Format(eventTimeLayout),
				EndTime:   now.Add(3 * time.Hour).UTC().Format(eventTimeLayout),
				TeamAFlag: "https://img.example/oliveira.png",
			},
		},
		{
			ID:    "50001",
			Title: "Old Match",
			Cat:   "Football",
			EventInfo: eventInfo{
				EventName: "Old Match Replay",
				StartTime: now.Add(-48 * time.Hour).UTC().Format(eventTimeLayout),
				EndTime:   now.Add(-46 * time.Hour).UTC().Format(eventTimeLayout),
			},
		},
	}
}

// testCategories builds the sports channel catalog.
func testCategories() []sportsCategory {
	return []sportsCategory{
		{ID: "1", Title: "TNT Sports", Image: "https://img.example/tnt.png", Cat: "Sports"},
		{ID: "2", Title: "beIN Sports", Cat: "Sports"},
	}
}

// testLanes builds channel lanes covering playable and skipped shapes.
func testLanes() []channelLane {
	return []channelLane{
		{
			Title: "TNT Sports 1 FHD",
			Link:  "https://cdn.example/live/tnt1/master.m3u8|User-Agent=CustomUA|Referer=https://sportzx.example/",
			Type:  "1",
		},
		{
			Title: "TNT Sports 1 FHD",
			Link:  "https://cdn.example/live/tnt1/master.m3u8|User-Agent=CustomUA|Referer=https://sportzx.example/",
			Type:  "1",
		},
		{
			Title: "TNT DRM",
			Link:  "https://cdn.example/live/dash/enc/abc/out/v1/xyz/cenc.mpd|User-Agent=CustomUA",
			API:   "keyid:key",
			Type:  "1",
		},
		{
			Title: "Backup HD",
			Link:  "https://proxy.example/playlist/123/load-playlist-multi?|Referer=https://gooz.example/",
			Type:  "0",
		},
		{
			Title: "Embed",
			Link:  "https://embed.example/ufc-fight-night",
			Type:  "2",
		},
		{
			Title: "Highlights MP4",
			Link:  "https://cdn.example/vod/highlights.mp4",
			Type:  "0",
		},
	}
}

// catalogServer serves the encrypted events, categories, and channel lanes.
func catalogServer(t *testing.T, events []event, categories []sportsCategory, lanes []channelLane) *httptest.Server {
	t.Helper()
	eventsBody := envelopeJSON(t, events)
	categoriesBody := envelopeV3JSON(t, categories)
	lanesBody := envelopeJSON(t, lanes)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/events.json":
			_, _ = w.Write(eventsBody)
		case "/cats/sports.json":
			_, _ = w.Write(categoriesBody)
		case "/channels/1.json":
			_, _ = w.Write(lanesBody)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func newTestClient(t *testing.T, server *httptest.Server) *Client {
	t.Helper()
	client, err := NewClientWithBase(server.URL, server.Client())
	if err != nil {
		t.Fatalf("NewClientWithBase: %v", err)
	}
	return client
}

func TestSportzXMetadata(t *testing.T) {
	client, err := NewClient()
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if client.Name() != "sportzx" {
		t.Errorf("Name = %q, want sportzx", client.Name())
	}
	if client.Alias() != "SportzX" {
		t.Errorf("Alias = %q, want SportzX", client.Alias())
	}
	modes := client.Modes()
	if len(modes) != 1 || modes[0].Name != provider.ModeLive {
		t.Fatalf("Modes = %+v, want live", modes)
	}
	features := client.Features(provider.ModeLive)
	if !features.AllowEmptyQuery || !features.NoCachedSearches {
		t.Errorf("live features = %+v, want empty-query browse and uncached searches", features)
	}
	if client.Features(provider.ModeTV) != (provider.Features{}) {
		t.Errorf("non-live features should be zero")
	}
}

func TestSportzXSearchBrowsesAndFilters(t *testing.T) {
	now := time.Now()
	client := newTestClient(t, catalogServer(t, testEvents(now), testCategories(), testLanes()))

	all, err := client.Search(context.Background(), "", provider.ModeLive)
	if err != nil {
		t.Fatalf("Search(empty): %v", err)
	}
	if len(all) != 4 {
		t.Fatalf("Search(empty) returned %d results, want 4 (2 events + 2 channels)", len(all))
	}
	// Airing events sort first, then upcoming events, then always-on channels.
	if all[0].Title != "UFC 335: Oliveira vs Lopes" || all[len(all)-1].Group != "Channel" {
		t.Fatalf("unexpected result order: first=%q last=%q", all[0].Title, all[len(all)-1].Title)
	}

	byTitle := make(map[string]provider.SearchResult, len(all))
	for _, result := range all {
		if result.Type != provider.ModeLive || result.MediaType != provider.MediaTypeLive {
			t.Errorf("result %q metadata = %+v", result.Title, result)
		}
		byTitle[result.Title] = result
	}

	ufc, ok := byTitle["UFC 335: Oliveira vs Lopes"]
	if !ok {
		t.Fatalf("missing UFC event; got %+v", all)
	}
	if ufc.ID != "sportzx:event:50004" || ufc.Group != "UFC" {
		t.Errorf("UFC event handle/group = (%q,%q)", ufc.ID, ufc.Group)
	}
	if !ufc.Live || ufc.StartsAt.IsZero() {
		t.Errorf("live event flags = Live:%v StartsAt:%v", ufc.Live, ufc.StartsAt)
	}
	if ufc.CoverURL != "https://img.example/oliveira.png" {
		t.Errorf("UFC cover = %q", ufc.CoverURL)
	}

	old := byTitle["Old Match Replay"]
	if old.Live {
		t.Errorf("past event must not be live: %+v", old)
	}

	tnt, ok := byTitle["TNT Sports"]
	if !ok {
		t.Fatalf("missing TNT Sports channel; got %+v", all)
	}
	if tnt.ID != "sportzx:channel:1" || !tnt.Live || tnt.Group != "Channel" {
		t.Errorf("channel result = %+v", tnt)
	}
	if len(tnt.Genres) != 1 || tnt.Genres[0] != "Sports" {
		t.Errorf("channel genres = %v, want [Sports]", tnt.Genres)
	}
	if tnt.CoverURL != "https://img.example/tnt.png" {
		t.Errorf("channel cover = %q", tnt.CoverURL)
	}

	tests := []struct {
		query string
		want  int
	}{
		{query: "ufc", want: 1},
		{query: "oliveira", want: 1},
		{query: "bein", want: 1},
		{query: "sports", want: 2},
	}
	for _, tt := range tests {
		results, err := client.Search(context.Background(), tt.query, provider.ModeLive)
		if err != nil {
			t.Fatalf("Search(%q): %v", tt.query, err)
		}
		if len(results) != tt.want {
			t.Errorf("Search(%q) returned %d results, want %d", tt.query, len(results), tt.want)
		}
	}

	if _, err := client.Search(context.Background(), "nonexistent", provider.ModeLive); !errors.Is(err, provider.ErrNoResults) {
		t.Errorf("Search(nonexistent) err = %v, want ErrNoResults", err)
	}
	if _, err := client.Search(context.Background(), "ufc", provider.ModeTV); !errors.Is(err, provider.ErrNoResults) {
		t.Errorf("Search(ModeTV) err = %v, want ErrNoResults", err)
	}
}

func TestSportzXEpisodesAndResolve(t *testing.T) {
	now := time.Now()
	client := newTestClient(t, catalogServer(t, testEvents(now), testCategories(), testLanes()))

	results, err := client.Search(context.Background(), "tnt", provider.ModeLive)
	if err != nil || len(results) != 1 {
		t.Fatalf("Search(tnt) = %+v, err %v", results, err)
	}
	episodes, err := client.FetchEpisodes(context.Background(), results[0])
	if err != nil {
		t.Fatalf("FetchEpisodes: %v", err)
	}
	if len(episodes) != 1 || episodes[0].ID != results[0].ID {
		t.Fatalf("FetchEpisodes = %+v", episodes)
	}

	sources, err := client.ResolveSource(context.Background(), results[0].ID, episodes[0])
	if err != nil {
		t.Fatalf("ResolveSource: %v", err)
	}
	if len(sources) != 3 {
		t.Fatalf("ResolveSource returned %d sources, want 3 (deduped HLS, playlist, MP4; DRM+embed skipped)", len(sources))
	}
	byURL := make(map[string]provider.MediaSource, len(sources))
	for _, source := range sources {
		byURL[source.URL] = source
	}

	hls, ok := byURL["https://cdn.example/live/tnt1/master.m3u8"]
	if !ok {
		t.Fatalf("missing HLS source; got %+v", sources)
	}
	if hls.Type != provider.SourceTypeHLS || hls.Height != 1080 || hls.Quality != "1080p" {
		t.Errorf("HLS source = %+v", hls)
	}
	if hls.UserAgent != "CustomUA" || hls.Referer != "https://sportzx.example/" {
		t.Errorf("HLS headers = UA:%q Referer:%q", hls.UserAgent, hls.Referer)
	}
	if hls.Backend != "TNT Sports 1 FHD" {
		t.Errorf("HLS backend = %q", hls.Backend)
	}
	if len(hls.ExtraArgs) != 0 {
		t.Errorf("extensioned playlist needs no demuxer args, got %v", hls.ExtraArgs)
	}

	playlist, ok := byURL["https://proxy.example/playlist/123/load-playlist-multi?"]
	if !ok {
		t.Fatalf("missing extensionless playlist source; got %+v", sources)
	}
	if playlist.Type != provider.SourceTypeHLS || playlist.Referer != "https://gooz.example/" {
		t.Errorf("playlist source = %+v", playlist)
	}
	if len(playlist.ExtraArgs) == 0 || !strings.Contains(strings.Join(playlist.ExtraArgs, " "), "--demuxer-lavf-format=hls") {
		t.Errorf("playlist ExtraArgs = %v, want forced HLS demuxer", playlist.ExtraArgs)
	}

	mp4, ok := byURL["https://cdn.example/vod/highlights.mp4"]
	if !ok {
		t.Fatalf("missing MP4 source; got %+v", sources)
	}
	if mp4.Type != provider.SourceTypeMP4 {
		t.Errorf("MP4 source type = %q", mp4.Type)
	}

	for _, source := range sources {
		if strings.Contains(source.URL, ".mpd") || strings.Contains(source.URL, "/embed") {
			t.Errorf("unplayable lane reached sources: %+v", source)
		}
	}

	// Episode handle is the fallback when the media ID is empty.
	if _, err := client.ResolveSource(context.Background(), "", provider.Episode{ID: results[0].ID}); err != nil {
		t.Errorf("ResolveSource via episode handle: %v", err)
	}
	if _, err := client.ResolveSource(context.Background(), "sportzx:channel:missing", provider.Episode{}); !errors.Is(err, provider.ErrNoSources) {
		t.Errorf("missing channel err = %v, want ErrNoSources", err)
	}
	if _, err := client.ResolveSource(context.Background(), "", provider.Episode{}); !errors.Is(err, provider.ErrNoSources) {
		t.Errorf("empty handle err = %v, want ErrNoSources", err)
	}
	if _, err := client.FetchEpisodes(context.Background(), provider.SearchResult{}); !errors.Is(err, provider.ErrNoEpisodes) {
		t.Errorf("empty series err = %v, want ErrNoEpisodes", err)
	}
}

func TestSportzXCatalogErrors(t *testing.T) {
	t.Run("both endpoints fail", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "down", http.StatusInternalServerError)
		}))
		defer server.Close()
		client := newTestClient(t, server)
		if _, err := client.Search(context.Background(), "", provider.ModeLive); err == nil {
			t.Fatal("expected an HTTP error")
		}
	})

	t.Run("envelope is not JSON", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("not json"))
		}))
		defer server.Close()
		client := newTestClient(t, server)
		if _, err := client.Search(context.Background(), "", provider.ModeLive); err == nil {
			t.Fatal("expected a decode error")
		}
	})

	t.Run("channels endpoint fails only affects resolve", func(t *testing.T) {
		now := time.Now()
		eventsBody := envelopeJSON(t, testEvents(now))
		categoriesBody := envelopeV3JSON(t, testCategories())
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/events.json":
				_, _ = w.Write(eventsBody)
			case "/cats/sports.json":
				_, _ = w.Write(categoriesBody)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()
		client := newTestClient(t, server)
		results, err := client.Search(context.Background(), "tnt", provider.ModeLive)
		if err != nil || len(results) != 1 {
			t.Fatalf("Search(tnt) = %+v, err %v", results, err)
		}
		if _, err := client.ResolveSource(context.Background(), results[0].ID, provider.Episode{}); err == nil {
			t.Fatal("expected a resolve error when channels endpoint is missing")
		}
	})
}

func TestSportzXLaneSourceHeaders(t *testing.T) {
	cases := []struct {
		name       string
		link       string
		wantURL    string
		wantUA     string
		wantRef    string
		wantCookie string
		wantExtra  map[string]string
	}{
		{
			name:      "user-agent and referer split on amp",
			link:      "http://stream.example/live.m3u8|User-Agent=Mozilla/5.0&Referer=https://ref.example/&Origin=https://origin.example",
			wantURL:   "http://stream.example/live.m3u8",
			wantUA:    "Mozilla/5.0",
			wantRef:   "https://ref.example/",
			wantExtra: map[string]string{"Origin": "https://origin.example"},
		},
		{
			name:       "cookie and referer",
			link:       "https://stream.example/live.m3u8|Referer=https://ref.example/&Cookie=a=b; c=d",
			wantURL:    "https://stream.example/live.m3u8",
			wantRef:    "https://ref.example/",
			wantCookie: "a=b; c=d",
			wantExtra:  map[string]string{},
		},
		{
			name:      "content fabric authorization query",
			link:      "https://host.contentfabric.io/qlibs/abc/hls-aes128/playlist.m3u8?authorization=TOKEN123&sid=ABC",
			wantURL:   "https://host.contentfabric.io/qlibs/abc/hls-aes128/playlist.m3u8?authorization=TOKEN123&sid=ABC",
			wantExtra: map[string]string{"Authorization": "TOKEN123"},
		},
		{
			name:      "query amp inside url is not a header",
			link:      "https://stream.example/stream.php?id=abc&e=.m3u8?|Referer=https://ref.example/",
			wantURL:   "https://stream.example/stream.php?id=abc&e=.m3u8?",
			wantRef:   "https://ref.example/",
			wantExtra: map[string]string{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source, ok := laneSource(channelLane{Title: "Auto", Link: tc.link})
			if !ok {
				t.Fatal("laneSource rejected a playable lane")
			}
			if source.URL != tc.wantURL {
				t.Errorf("URL = %q, want %q", source.URL, tc.wantURL)
			}
			if source.UserAgent != tc.wantUA {
				t.Errorf("UserAgent = %q, want %q", source.UserAgent, tc.wantUA)
			}
			if source.Referer != tc.wantRef {
				t.Errorf("Referer = %q, want %q", source.Referer, tc.wantRef)
			}
			if source.CookieHeader != tc.wantCookie {
				t.Errorf("CookieHeader = %q, want %q", source.CookieHeader, tc.wantCookie)
			}
			if len(source.ExtraHeaders) != len(tc.wantExtra) {
				t.Fatalf("ExtraHeaders = %v, want %v", source.ExtraHeaders, tc.wantExtra)
			}
			for key, want := range tc.wantExtra {
				if got := source.ExtraHeaders[key]; got != want {
					t.Errorf("ExtraHeaders[%q] = %q, want %q", key, got, want)
				}
			}
		})
	}
}

func TestSportzXLaneSourceFiltering(t *testing.T) {
	sources := make([]provider.MediaSource, 0)
	for _, lane := range testLanes() {
		if source, ok := laneSource(lane); ok {
			sources = append(sources, source)
		}
	}
	for _, source := range sources {
		if source.Type != provider.SourceTypeHLS && source.Type != provider.SourceTypeMP4 {
			t.Errorf("unexpected source type %q", source.Type)
		}
		if source.Backend == "" {
			t.Errorf("source missing backend label: %+v", source)
		}
	}
}
