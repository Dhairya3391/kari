package xanime

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"kari/internal/config"
	"kari/internal/provider"
)

func writeJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Fatalf("encode json: %v", err)
	}
}

func newTestClient(t *testing.T, mux *http.ServeMux) *Client {
	t.Helper()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c, err := NewClientWithBase(srv.URL)
	if err != nil {
		t.Fatalf("NewClientWithBase: %v", err)
	}
	return c
}

func TestSearchMapsResults(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/z2/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("method=%s", r.Method)
		}
		if got := r.Header.Get("Referer"); got != config.XanimeReferer {
			t.Fatalf("referer=%q", got)
		}
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode: %v", err)
		}
		q, _ := req["query"].(string)
		if !strings.Contains(q, "get_q27") {
			t.Fatalf("query=%q", q)
		}
		vars, _ := req["variables"].(map[string]any)
		sel, _ := vars["select"].(map[string]any)
		if sel["word"] != "naruto" {
			t.Fatalf("word=%v", sel["word"])
		}
		writeJSON(t, w, map[string]any{
			"data": map[string]any{
				"get_q27": map[string]any{
					"items": []any{
						map[string]any{"id": "96292", "data": map[string]any{
							"ani_id": "96292", "ani_id_mal": "40748", "al_id": "113415",
							"info_title": "Jujutsu Kaisen", "info_title_eng": "JUJUTSU KAISEN",
							"aniPath": "/title/96292-jujutsu-kaisen", "urlCover600": "/media/acv/c7b/cover.jpeg",
							"info_meta_type": []string{"TV"}, "info_meta_year": 2020,
							"info_meta_genre": []string{"action", "drama"}, "info_filmdesc": "desc",
						}},
						map[string]any{"id": "97135", "data": map[string]any{
							"ani_id": "97135", "ani_id_mal": "442", "al_id": "442",
							"info_title": "Naruto Movie 1", "info_title_eng": "Naruto the Movie: Ninja Clash in the Land of Snow",
							"urlCover600":    "https://cdn.example/cover.jpg",
							"info_meta_type": []string{"Movie"}, "info_meta_year": 2004,
						}},
					},
				},
			},
		})
	})
	c := newTestClient(t, mux)

	got, err := c.Search(context.Background(), "naruto", provider.ModeAnime)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len=%d", len(got))
	}
	if got[0].Title != "JUJUTSU KAISEN" || got[0].ID != "96292" || got[0].AniListID != 113415 || got[0].MALID != 40748 {
		t.Fatalf("got[0]=%+v", got[0])
	}
	if got[0].MediaType != provider.MediaTypeAnime || got[0].Year != "2020" {
		t.Fatalf("type/year=%q/%q", got[0].MediaType, got[0].Year)
	}
	if got[0].CoverURL != c.baseURL+"/media/acv/c7b/cover.jpeg" {
		t.Fatalf("cover=%q", got[0].CoverURL)
	}
	if got[1].MediaType != provider.MediaTypeMovie || got[1].CoverURL != "https://cdn.example/cover.jpg" {
		t.Fatalf("movie=%+v", got[1])
	}
}

func TestSearchNoResults(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/z2/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{"data": map[string]any{"get_q27": map[string]any{"items": []any{}}}})
	})
	c := newTestClient(t, mux)
	_, err := c.Search(context.Background(), "missing", provider.ModeAnime)
	if !errors.Is(err, provider.ErrNoResults) {
		t.Fatalf("err=%v", err)
	}
}

func TestFetchEpisodesEmitsAvailableAudio(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/z2/", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		vars, _ := req["variables"].(map[string]any)
		sel, _ := vars["select"].(map[string]any)
		page, _ := sel["page"].(float64)
		switch int(page) {
		case 1:
			writeJSON(t, w, map[string]any{"data": map[string]any{"get_q01": map[string]any{
				"paging": map[string]any{"total": 2, "pages": 2, "page": 1, "next": 2},
				"items": []any{map[string]any{"id": "ep1", "data": map[string]any{
					"ani_id": "96292", "ep_id": "32090083", "ep_index": 1, "ep_title": "Episode 1", "epPath": "/title/96292/32090083-episode-1",
					"sourcesNode_list": []any{
						map[string]any{"id": "s1", "data": map[string]any{"sou_id": "1", "src_type": "sub", "src_server": 0}},
						map[string]any{"id": "s2", "data": map[string]any{"sou_id": "2", "src_type": "dub", "src_server": 0}},
					},
				}}},
			}}})
		case 2:
			writeJSON(t, w, map[string]any{"data": map[string]any{"get_q01": map[string]any{
				"paging": map[string]any{"total": 2, "pages": 2, "page": 2, "next": 0},
				"items": []any{map[string]any{"id": "ep2", "data": map[string]any{
					"ani_id": "96292", "ep_id": "32090084", "ep_index": 2, "ep_title": "", "epPath": "/title/96292/32090084-episode-2",
					"sourcesNode_list": []any{
						map[string]any{"id": "s3", "data": map[string]any{"sou_id": "3", "src_type": "sub", "src_server": 0}},
					},
				}}},
			}}})
		default:
			t.Fatalf("unexpected page %v", page)
		}
	})
	c := newTestClient(t, mux)

	got, err := c.FetchEpisodes(context.Background(), provider.SearchResult{ID: "96292", Provider: providerID, Title: "Jujutsu Kaisen"})
	if err != nil {
		t.Fatalf("FetchEpisodes: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("len=%d %+v", len(got), got)
	}
	if got[0].Episode != 1 || got[0].Audio != provider.AudioSub || got[0].ID != "watch/xanime/96292/32090083/sub/1" {
		t.Fatalf("ep0=%+v", got[0])
	}
	if got[1].Episode != 1 || got[1].Audio != provider.AudioDub {
		t.Fatalf("ep1=%+v", got[1])
	}
	if got[2].Episode != 2 || got[2].Audio != provider.AudioSub || got[2].Title != "Episode 2" {
		t.Fatalf("ep2=%+v", got[2])
	}
}

func TestResolveSourceFiltersAudioAndMapsTracks(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/z2/", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		q, _ := req["query"].(string)
		if !strings.Contains(q, "get_q07") {
			t.Fatalf("query=%q", q)
		}
		writeJSON(t, w, map[string]any{"data": map[string]any{"get_q07": map[string]any{
			"id": "32090083",
			"data": map[string]any{
				"ani_id": "96292", "ep_id": "32090083", "ep_index": 1, "ep_title": "Episode 1",
				"sourcesNode_list": []any{
					map[string]any{"id": "1291555", "data": map[string]any{
						"sou_id": "1291555", "src_name": "Vidplay", "src_type": "sub",
						"souPath": "https://cdn.example/sub/master.m3u8?e=1&s=abc",
						"track": []any{
							map[string]any{"label": "English", "kind": "captions", "default": true, "trackPath": "https://cdn.example/en.vtt?e=1"},
							map[string]any{"label": "", "kind": "thumbnails", "default": false, "trackPath": "https://cdn.example/thumbs.vtt"},
						},
						"jump": map[string]any{"intro": map[string]any{"start": 90.0, "end": 180.0}, "outro": map[string]any{"start": nil, "end": nil}},
					}},
					map[string]any{"id": "1291554", "data": map[string]any{
						"sou_id": "1291554", "src_name": "Vidplay", "src_type": "dub",
						"souPath": "https://cdn.example/dub/master.m3u8?e=1&s=def",
						"track":   []any{}, "jump": map[string]any{"intro": map[string]any{"start": nil, "end": nil}, "outro": map[string]any{"start": nil, "end": nil}},
					}},
				},
			},
		}}})
	})
	c := newTestClient(t, mux)

	got, err := c.ResolveSource(context.Background(), "96292", provider.Episode{
		ID: "watch/xanime/96292/32090083/sub/1", Episode: 1, Audio: provider.AudioSub,
	})
	if err != nil {
		t.Fatalf("ResolveSource: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("len=%d %+v", len(got), got)
	}
	src := got[0]
	if src.URL != "https://cdn.example/sub/master.m3u8?e=1&s=abc" || src.Type != provider.SourceTypeHLS {
		t.Fatalf("src=%+v", src)
	}
	if src.Audio.Track != provider.TrackSub || src.Backend != "Vidplay" {
		t.Fatalf("audio/backend=%+v", src.Audio)
	}
	if src.Referer != config.XanimeReferer || src.UserAgent != config.DesktopUserAgent {
		t.Fatalf("headers ref=%q ua=%q", src.Referer, src.UserAgent)
	}
	if len(src.Subtitles) != 1 || src.Subtitles[0].Language != "en" || !src.Subtitles[0].Default {
		t.Fatalf("subs=%+v", src.Subtitles)
	}
	if src.SubType != provider.SubTypeSoft {
		t.Fatalf("subType=%q", src.SubType)
	}
	if src.SkipTimes == nil || src.SkipTimes.OpStart != 90 || src.SkipTimes.OpEnd != 180 {
		t.Fatalf("skip=%+v", src.SkipTimes)
	}
}

func TestResolveSourceDubUnavailable(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/z2/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{"data": map[string]any{"get_q07": map[string]any{
			"id": "ep1", "data": map[string]any{
				"ani_id": "1", "ep_id": "ep1", "ep_index": 1,
				"sourcesNode_list": []any{
					map[string]any{"id": "s1", "data": map[string]any{"src_type": "sub", "souPath": "https://cdn.example/sub.m3u8"}},
				},
			},
		}}})
	})
	c := newTestClient(t, mux)
	_, err := c.ResolveSource(context.Background(), "1", provider.Episode{ID: "watch/xanime/1/ep1/dub/1", Episode: 1, Audio: provider.AudioDub})
	if !errors.Is(err, provider.ErrAudioUnavailable) {
		t.Fatalf("err=%v", err)
	}
}

func TestResolveSourceCrossProviderByAniListID(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/z2/", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		q, _ := req["query"].(string)
		vars, _ := req["variables"].(map[string]any)
		sel, _ := vars["select"].(map[string]any)
		switch {
		case strings.Contains(q, "get_q27"):
			if sel["al_id"] != "113415" {
				t.Fatalf("al_id=%v", sel["al_id"])
			}
			writeJSON(t, w, map[string]any{"data": map[string]any{"get_q27": map[string]any{
				"items": []any{map[string]any{"id": "96292", "data": map[string]any{
					"ani_id": "96292", "al_id": "113415", "info_title": "Jujutsu Kaisen", "info_title_eng": "JUJUTSU KAISEN",
				}}},
			}}})
		case strings.Contains(q, "get_q01"):
			writeJSON(t, w, map[string]any{"data": map[string]any{"get_q01": map[string]any{
				"paging": map[string]any{"total": 1, "pages": 1, "page": 1, "next": 0},
				"items": []any{map[string]any{"id": "ep1", "data": map[string]any{
					"ani_id": "96292", "ep_id": "32090083", "ep_index": 1, "ep_title": "Episode 1",
					"sourcesNode_list": []any{map[string]any{"id": "s1", "data": map[string]any{"sou_id": "1", "src_type": "sub"}}},
				}}},
			}}})
		case strings.Contains(q, "get_q07"):
			if sel["id"] != "32090083" {
				t.Fatalf("ep id=%v", sel["id"])
			}
			writeJSON(t, w, map[string]any{"data": map[string]any{"get_q07": map[string]any{
				"id": "32090083", "data": map[string]any{
					"ani_id": "96292", "ep_id": "32090083", "ep_index": 1,
					"sourcesNode_list": []any{map[string]any{"id": "s1", "data": map[string]any{
						"src_type": "sub", "src_name": "Vidplay", "souPath": "https://cdn.example/sub.m3u8",
						"track": []any{}, "jump": map[string]any{"intro": map[string]any{"start": nil, "end": nil}, "outro": map[string]any{"start": nil, "end": nil}},
					}}},
				},
			}}})
		default:
			t.Fatalf("unexpected query: %q", q)
		}
	})
	c := newTestClient(t, mux)

	got, err := c.ResolveSource(context.Background(), "113415", provider.Episode{
		ID: "some-other-provider-ep", Episode: 1, Audio: provider.AudioSub,
	})
	if err != nil {
		t.Fatalf("ResolveSource: %v", err)
	}
	if len(got) != 1 || got[0].URL != "https://cdn.example/sub.m3u8" {
		t.Fatalf("got=%+v", got)
	}
}
