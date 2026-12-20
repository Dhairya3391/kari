package videasy

import (
	"testing"

	"kari/internal/config"
	"kari/internal/provider"
	"kari/internal/tmdb"
)

func TestNewClientWithURLsValidatesEndpoints(t *testing.T) {
	keyPool := tmdb.NewKeyPool([]string{"key"})
	if _, err := NewClientWithURLs(keyPool, "", "https://player.example", "key"); err == nil {
		t.Fatal("constructor accepted an empty API base")
	}
	if _, err := NewClientWithURLs(keyPool, "https://api.example", "", "key"); err == nil {
		t.Fatal("constructor accepted an empty player base")
	}
	if _, err := NewClientWithURLs(keyPool, "https://api.example", "https://player.example", ""); err == nil {
		t.Fatal("constructor accepted an empty cap key")
	}
}

func TestParseCoordinates(t *testing.T) {
	tests := []struct {
		name       string
		mediaID    string
		episode    provider.Episode
		wantID     int
		wantType   string
		wantSeason int
		wantEp     int
		wantError  bool
	}{
		{name: "movie", mediaID: "42", wantID: 42, wantType: provider.MediaTypeMovie, wantSeason: 1, wantEp: 1},
		{name: "episode", mediaID: "42", episode: provider.Episode{Season: 2, Episode: 3}, wantID: 42, wantType: provider.MediaTypeTV, wantSeason: 2, wantEp: 3},
		{name: "episode uses TMDB id", mediaID: "invalid", episode: provider.Episode{TMDBID: 99, Season: 1, Episode: 4}, wantID: 99, wantType: provider.MediaTypeTV, wantSeason: 1, wantEp: 4},
		{name: "invalid id", mediaID: "invalid", wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, mediaType, season, episode, err := parseCoordinates(tt.mediaID, tt.episode)
			if (err != nil) != tt.wantError {
				t.Fatalf("parseCoordinates error = %v, wantError %t", err, tt.wantError)
			}
			if tt.wantError {
				return
			}
			if id != tt.wantID || mediaType != tt.wantType || season != tt.wantSeason || episode != tt.wantEp {
				t.Errorf("parseCoordinates = (%d, %q, %d, %d), want (%d, %q, %d, %d)",
					id, mediaType, season, episode, tt.wantID, tt.wantType, tt.wantSeason, tt.wantEp)
			}
		})
	}
}

func TestMediaSourceFor(t *testing.T) {
	source, ok := mediaSourceFor("hls-central", laneStream{Kind: "m3u8", URL: "https://cdn.example/master", Label: "1080p"}, "https://player.example/movie/42")
	if !ok {
		t.Fatal("mediaSourceFor rejected a supported HLS stream")
	}
	if source.Type != provider.SourceTypeHLS || source.Quality != "1080p" || source.Backend != "Hls-central" {
		t.Errorf("source metadata = %+v", source)
	}
	if source.Referer != "https://player.example/movie/42" || source.UserAgent != config.DesktopUserAgent {
		t.Errorf("source headers = %+v", source)
	}
	if _, ok := mediaSourceFor("lane", laneStream{Kind: "dash", URL: "https://cdn.example/stream"}, ""); ok {
		t.Fatal("mediaSourceFor accepted an unsupported DASH stream")
	}
}
