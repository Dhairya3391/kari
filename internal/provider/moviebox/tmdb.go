package moviebox

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"kari/internal/config"
	"kari/internal/logging"
	"kari/internal/provider"
)

// tmdbIDLimit separates TMDB ids from MovieBox's 18-digit subject ids.
const tmdbIDLimit = 1_000_000_000

var (
	reTitleTag    = regexp.MustCompile(`\[[^\]]*\]|\([^)]*\)`)
	reTitleSeason = regexp.MustCompile(`(?i)\s+(?:s\d+(?:\s*[-–]\s*s?\d+)?|season\s+\d+(?:\s*[-–]\s*(?:season\s*)?\d+)?)\s*$`)
)

// resolveSubjectID maps a small numeric TMDB id to MovieBox's own subject id
// so playback selected from a TMDB-keyed provider still resolves through
// MovieBox. MovieBox's own subject ids pass through untouched.
func (c *Client) resolveSubjectID(ctx context.Context, mediaID string, isSeries bool) string {
	raw := strings.TrimSpace(mediaID)
	if raw == "" {
		return ""
	}
	tmdbID, err := strconv.Atoi(raw)
	if err != nil || tmdbID <= 0 || tmdbID >= tmdbIDLimit {
		return raw
	}
	key := fmt.Sprintf("%t:%d", isSeries, tmdbID)
	if cached := c.cachedMatch(key); cached != "" {
		return cached
	}
	subjectID, err := c.lookupTMDBSubject(ctx, tmdbID, isSeries)
	if err != nil {
		logging.Debug("moviebox tmdb subject lookup failed", "tmdbId", tmdbID, "isSeries", isSeries, "err", err)
		return raw
	}
	c.storeMatch(key, subjectID)
	return subjectID
}

// lookupTMDBSubject finds the MovieBox subject matching a TMDB title.
func (c *Client) lookupTMDBSubject(ctx context.Context, tmdbID int, isSeries bool) (string, error) {
	titles, year, err := c.fetchTMDBTitles(ctx, tmdbID, isSeries)
	if err != nil {
		return "", err
	}
	mode := provider.ModeMovies
	if isSeries {
		mode = provider.ModeTV
	}
	for _, title := range titles {
		for _, query := range seriesQueryVariants(title) {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			results, err := c.Search(ctx, query, mode)
			if err != nil {
				continue
			}
			if subjectID, ok := pickMovieBoxMatch(title, year, results); ok {
				return subjectID, nil
			}
		}
	}
	return "", fmt.Errorf("no moviebox subject for tmdb id %d", tmdbID)
}

// tmdbDetails is the subset of TMDB title details needed to match MovieBox.
type tmdbDetails struct {
	Name          string `json:"name"`
	Title         string `json:"title"`
	OriginalName  string `json:"original_name"`
	OriginalTitle string `json:"original_title"`
	FirstAirDate  string `json:"first_air_date"`
	ReleaseDate   string `json:"release_date"`
	Alternative   struct {
		Results []struct {
			Title string `json:"title"`
		} `json:"results"`
		Titles []struct {
			Title string `json:"title"`
		} `json:"titles"`
	} `json:"alternative_titles"`
}

// fetchTMDBTitles returns candidate titles and release year for a TMDB id.
func (c *Client) fetchTMDBTitles(ctx context.Context, tmdbID int, isSeries bool) ([]string, string, error) {
	if c.keyPool == nil {
		return nil, "", fmt.Errorf("tmdb key pool is nil")
	}
	base := c.tmdbBase
	if base == "" {
		base = config.TMDBAPIBase
	}
	media := "movie"
	if isSeries {
		media = "tv"
	}
	for {
		key, err := c.keyPool.NextKey()
		if err != nil {
			return nil, "", err
		}
		target := fmt.Sprintf("%s/%s/%d?api_key=%s&append_to_response=alternative_titles",
			base, media, tmdbID, url.QueryEscape(key))
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, "", err
		}
		req.Header.Set("User-Agent", config.DesktopUserAgent)
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, "", err
		}
		if resp.StatusCode == http.StatusUnauthorized {
			resp.Body.Close()
			c.keyPool.MarkFailed(key)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, "", fmt.Errorf("tmdb details status %d", resp.StatusCode)
		}
		var payload tmdbDetails
		err = json.NewDecoder(resp.Body).Decode(&payload)
		resp.Body.Close()
		if err != nil {
			return nil, "", fmt.Errorf("decode tmdb details: %w", err)
		}
		primary, original, date := payload.Title, payload.OriginalTitle, payload.ReleaseDate
		if isSeries {
			primary, original, date = payload.Name, payload.OriginalName, payload.FirstAirDate
		}
		seen := make(map[string]struct{})
		var titles []string
		add := func(raw string, allowNonASCII bool) {
			title := strings.TrimSpace(raw)
			if title == "" {
				return
			}
			if !allowNonASCII && !isASCII(title) {
				return
			}
			key := strings.ToLower(title)
			if _, dup := seen[key]; dup {
				return
			}
			seen[key] = struct{}{}
			titles = append(titles, title)
		}
		add(primary, true)
		add(original, true)
		for _, alt := range payload.Alternative.Results {
			if len(titles) >= 8 {
				break
			}
			add(alt.Title, false)
		}
		for _, alt := range payload.Alternative.Titles {
			if len(titles) >= 8 {
				break
			}
			add(alt.Title, false)
		}
		return titles, extractYear(date), nil
	}
}

func isASCII(s string) bool {
	for _, r := range s {
		if r > unicode.MaxASCII {
			return false
		}
	}
	return true
}

// seriesQueryVariants builds search queries for a title. MovieBox's search
// matches the queried phrase closely, so branded prefixes like "Marvel's" can
// hide a catalog entry that exists without the prefix.
// shortcut: only up to two leading words are shaved; widen if catalogs add
// longer branded prefixes.
func seriesQueryVariants(title string) []string {
	fields := strings.Fields(title)
	if len(fields) == 0 {
		return nil
	}
	limit := min(len(fields), 3)
	out := make([]string, 0, limit)
	seen := make(map[string]struct{}, limit)
	for start := 0; start < limit; start++ {
		query := strings.Join(fields[start:], " ")
		key := strings.ToLower(query)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, query)
	}
	return out
}

// pickMovieBoxMatch selects the search row whose title and year match.
func pickMovieBoxMatch(expectedTitle, expectedYear string, results []provider.SearchResult) (string, bool) {
	want := titleTokens(expectedTitle)
	if len(want) == 0 {
		return "", false
	}
	bestScore := 0
	bestID := ""
	for _, result := range results {
		if result.ID == "" {
			continue
		}
		if expectedYear != "" && result.Year != "" && result.Year != expectedYear {
			continue
		}
		score := titleMatchScore(want, expectedTitle, expectedYear, result)
		if score > bestScore {
			bestScore = score
			bestID = result.ID
		}
	}
	return bestID, bestID != ""
}

// titleMatchScore ranks a candidate title; exact normalized equality beats a
// token-run match caused by a missing prefix or suffix.
func titleMatchScore(want []string, expectedTitle, expectedYear string, result provider.SearchResult) int {
	got := titleTokens(result.Title)
	if len(got) == 0 {
		return 0
	}
	score := 0
	switch {
	case slices.Equal(want, got):
		score = 100
	case containsTokenRun(want, got):
		score = 60 + len(got)
	case containsTokenRun(got, want):
		score = 40 + len(want)
	default:
		return 0
	}
	if expectedYear != "" && result.Year == expectedYear {
		score += 20
	}
	score -= titleTagPenalty(expectedTitle, result.Title)
	return score
}

// titleTokens normalizes a title for matching: tags, season ranges and
// punctuation are stripped so "Ultimate Spider-Man S1-S4" matches
// "Ultimate Spider-Man".
func titleTokens(raw string) []string {
	cleaned := reTitleTag.ReplaceAllString(raw, " ")
	cleaned = strings.TrimSpace(reTitleSeason.ReplaceAllString(cleaned, " "))
	cleaned = strings.ToLower(cleaned)
	cleaned = strings.NewReplacer("'", "", "’", "").Replace(cleaned)
	return strings.FieldsFunc(cleaned, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

// containsTokenRun reports whether needle appears contiguously in haystack.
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

// titleTagPenalty demotes region/language-tagged variants such as "[Hindi]"
// unless the requested title carries the same tag.
func titleTagPenalty(expectedTitle, candidateTitle string) int {
	tags := reTitleTag.FindAllString(candidateTitle, -1)
	if len(tags) == 0 {
		return 0
	}
	lowerExpected := strings.ToLower(expectedTitle)
	penalty := 0
	for _, tag := range tags {
		inner := strings.ToLower(strings.Trim(tag, "[]()"))
		if inner == "" {
			continue
		}
		if _, err := strconv.Atoi(inner); err == nil {
			continue
		}
		if !strings.Contains(lowerExpected, inner) {
			penalty += 25
		}
	}
	return penalty
}

func (c *Client) cachedMatch(key string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.matchCache[key]
}

func (c *Client) storeMatch(key, subjectID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.matchCache == nil {
		c.matchCache = make(map[string]string)
	}
	c.matchCache[key] = subjectID
}
