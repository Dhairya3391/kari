package kartoons

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"unicode"

	"kari/internal/config"
	"kari/internal/provider"
)

type tmdbDetails struct {
	Title         string `json:"title"`
	Name          string `json:"name"`
	OriginalTitle string `json:"original_title"`
	OriginalName  string `json:"original_name"`
	ReleaseDate   string `json:"release_date"`
	FirstAirDate  string `json:"first_air_date"`
	PosterPath    string `json:"poster_path"`
	Alternative   struct {
		Results []struct {
			Title string `json:"title"`
		} `json:"results"`
		Titles []struct {
			Title string `json:"title"`
		} `json:"titles"`
	} `json:"alternative_titles"`
}

// tmdbTitle is the TMDB identity used to match a Kartoons catalog row.
type tmdbTitle struct {
	titles  []string
	queries []string
	year    string
	poster  string
}

// fetchTMDBTitle reads the title, year, poster and alternative titles for one
// TMDB id so a Kartoons catalog row can be matched by more than its name.
func (c *Client) fetchTMDBTitle(ctx context.Context, tmdbID int, isSeries bool) (tmdbTitle, error) {
	if c.keyPool == nil {
		return tmdbTitle{}, fmt.Errorf("tmdb key pool is nil")
	}
	base := strings.TrimRight(strings.TrimSpace(c.tmdbBase), "/")
	if base == "" {
		base = config.TMDBAPIBase
	}
	mediaType := "movie"
	if isSeries {
		mediaType = "tv"
	}
	for {
		key, err := c.keyPool.NextKey()
		if err != nil {
			return tmdbTitle{}, err
		}
		endpoint := fmt.Sprintf("%s/%s/%d?api_key=%s&append_to_response=alternative_titles",
			base, mediaType, tmdbID, url.QueryEscape(key))
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return tmdbTitle{}, fmt.Errorf("create tmdb details request: %w", err)
		}
		req.Header.Set("User-Agent", config.DesktopUserAgent)
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return tmdbTitle{}, fmt.Errorf("tmdb details request: %w", err)
		}
		if resp.StatusCode == http.StatusUnauthorized {
			resp.Body.Close()
			c.keyPool.MarkFailed(key)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return tmdbTitle{}, &provider.HTTPError{Code: resp.StatusCode, URL: base}
		}
		var payload tmdbDetails
		decodeErr := json.NewDecoder(resp.Body).Decode(&payload)
		resp.Body.Close()
		if decodeErr != nil {
			return tmdbTitle{}, fmt.Errorf("decode tmdb details: %w", decodeErr)
		}
		return newTMDBTitle(payload, isSeries), nil
	}
}

func newTMDBTitle(payload tmdbDetails, isSeries bool) tmdbTitle {
	primary, original, date := payload.Title, payload.OriginalTitle, payload.ReleaseDate
	if isSeries {
		primary, original, date = payload.Name, payload.OriginalName, payload.FirstAirDate
	}
	info := tmdbTitle{
		year:   firstYear(date),
		poster: posterFile(payload.PosterPath),
	}
	info.titles = appendUniqueTitle(info.titles, primary)
	info.titles = appendUniqueTitle(info.titles, original)
	info.queries = appendUniqueTitle(info.queries, primary)
	info.queries = appendUniqueTitle(info.queries, original)
	for _, alt := range payload.Alternative.Results {
		info.queries = appendUniqueTitle(info.queries, alt.Title)
	}
	for _, alt := range payload.Alternative.Titles {
		info.queries = appendUniqueTitle(info.queries, alt.Title)
	}
	for _, title := range append([]string(nil), info.queries...) {
		fields := strings.Fields(title)
		if len(fields) <= 1 {
			continue
		}
		// Branded prefixes such as "Marvel's" are common on TMDB but absent
		// from some provider catalogs; the stripped title is a fallback query.
		info.queries = appendUniqueTitle(info.queries, strings.Join(fields[1:], " "))
	}
	return info
}

func appendUniqueTitle(list []string, raw string) []string {
	title := strings.TrimSpace(raw)
	if title == "" {
		return list
	}
	for _, existing := range list {
		if strings.EqualFold(existing, title) {
			return list
		}
	}
	return append(list, title)
}

// pickCatalogMatch selects the catalog row matching the TMDB title, preferring
// an exact TMDB poster match and rejecting rows with a conflicting year.
func pickCatalogMatch(info tmdbTitle, items []catalogItem) (catalogItem, bool) {
	bestScore := 0
	var best catalogItem
	for _, item := range items {
		if strings.TrimSpace(item.ID) == "" || strings.TrimSpace(item.Name) == "" {
			continue
		}
		itemYearValue := firstYear(item.ReleaseInfo)
		if info.year != "" && itemYearValue != "" && itemYearValue != info.year {
			continue
		}
		score := 0
		if info.poster != "" && posterFile(item.Poster) == info.poster {
			score += 100
		}
		titleScore := 0
		for _, want := range info.titles {
			titleScore = max(titleScore, matchTitleScore(titleTokens(want), item.Name))
		}
		if score == 0 && titleScore == 0 {
			continue
		}
		score += titleScore
		if info.year != "" && itemYearValue == info.year {
			score += 20
		}
		if score > bestScore {
			bestScore = score
			best = item
		}
	}
	return best, bestScore > 0
}

func matchTitleScore(want []string, raw string) int {
	got := titleTokens(raw)
	if len(want) == 0 || len(got) == 0 {
		return 0
	}
	switch {
	case slices.Equal(want, got):
		return 100
	case containsTokenRun(want, got):
		return 60 + len(want)
	case containsTokenRun(got, want):
		return 40 + len(got)
	default:
		return 0
	}
}

func titleTokens(raw string) []string {
	cleaned := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(raw, "'", ""), "’", ""))
	return strings.FieldsFunc(cleaned, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

func containsTokenRun(haystack, needle []string) bool {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return false
	}
	for start := 0; start+len(needle) <= len(haystack); start++ {
		if slices.Equal(haystack[start:start+len(needle)], needle) {
			return true
		}
	}
	return false
}

func firstYear(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) < 4 {
		return ""
	}
	for _, r := range raw[:4] {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return raw[:4]
}

func posterFile(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	cleaned := strings.TrimRight(parsed.Path, "/")
	if cleaned == "" {
		return ""
	}
	return path.Base(cleaned)
}
