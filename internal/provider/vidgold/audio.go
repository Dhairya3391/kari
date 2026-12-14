// Dubbed-audio support for VidGold.
//
// The player offers audio languages the API's spoken_languages list cannot
// describe: it asks /vd/v1/<key>/langs for the title's dub catalog and plays a
// dub by re-requesting the Ingot lane with `audio=<code>`. A reply only counts
// as that dub when its source carries the same audio code. This file mirrors
// that protocol so Kari can show and filter the same dubbed rows.
package vidgold

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"

	"kari/internal/lang"
	"kari/internal/logging"
	"kari/internal/provider"
	"kari/internal/provider/kit"
	"kari/internal/timeouts"
)

const (
	// dubLaneKey is the only lane VidGold serves dubbed audio from: the player
	// appends `audio` to Ingot requests alone. Probing other lanes would add
	// load without ever answering a dub.
	dubLaneKey = "s3"
	// maxDubLanguages caps one title's dub fan-out the same way the player
	// caps its language menu.
	maxDubLanguages = 12
	// dubConcurrency bounds simultaneous dub probes so a title with many
	// languages cannot flood the API.
	dubConcurrency = 4
)

var reDubCode = regexp.MustCompile(`^[a-z0-9-]{2,24}$`)

// dubCodeAliases folds the site's non-ISO codes onto canonical ones. The API
// names regional Spanish and Brazilian Portuguese tracks "esla" and "ptbr";
// neither is a usable --alang value, so rows must carry the canonical form.
var dubCodeAliases = map[string]string{
	"esla": "es",
	"ptbr": "pt",
}

// dubAudio identifies one dubbed audio track: Raw is the selector sent as the
// `audio` parameter, Language is its canonical Kari code.
type dubAudio struct {
	Raw      string
	Language string
}

// dubLanguageResponse is the /langs payload. Only the dub list matters; the
// status flags mean "no answer yet" and must not be read as "no dubs".
type dubLanguageResponse struct {
	Unknown bool `json:"unknown"`
	Busy    bool `json:"busy"`
	Off     bool `json:"off"`
	Langs   []struct {
		Code string `json:"c"`
		Name string `json:"n"`
	} `json:"langs"`
}

// dubKey builds the player's lookup key: the title coordinates joined with
// colons, then URL-safe base64 without padding. Movies carry empty season and
// episode slots so the same key shape serves both content types.
func dubKey(mediaType string, tmdbID, season, epNum int, code string) string {
	var raw string
	if mediaType == provider.MediaTypeTV {
		raw = fmt.Sprintf("tv:%d:%d:%d", tmdbID, season, epNum)
	} else {
		raw = fmt.Sprintf("movie:%d::", tmdbID)
	}
	if code != "" {
		raw += ":" + code
	}
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// canonicalDubCode converts one upstream audio code to the code Kari filters
// and ranks with.
func canonicalDubCode(raw string) string {
	code := lang.Normalize(raw)
	if alias, ok := dubCodeAliases[code]; ok {
		return alias
	}
	return code
}

// fetchDubLanguages lists the dubbed languages the API advertises for one
// title. Any failure yields no languages: dubs are optional metadata and must
// never fail a resolve.
func (c *Client) fetchDubLanguages(ctx context.Context, tmdbID int, mediaType string, season, epNum int) []dubAudio {
	target := c.apiBase + "/vd/v1/" + dubKey(mediaType, tmdbID, season, epNum, "") + "/langs"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		logging.Debug("vidgold dub languages request failed", "err", err)
		return nil
	}
	c.applyAPIHeaders(req, mediaType, tmdbID, season, epNum)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		logging.Debug("vidgold dub languages fetch failed", "err", err)
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		logging.Debug("vidgold dub languages status", "status", resp.StatusCode)
		return nil
	}

	var data dubLanguageResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAPIBytes)).Decode(&data); err != nil {
		logging.Debug("vidgold dub languages decode failed", "err", err)
		return nil
	}
	if data.Unknown || data.Busy || data.Off {
		return nil
	}

	languages := make([]dubAudio, 0, len(data.Langs))
	seen := make(map[string]bool, len(data.Langs))
	for _, entry := range data.Langs {
		raw := strings.ToLower(strings.TrimSpace(entry.Code))
		if !reDubCode.MatchString(raw) {
			continue
		}
		code := canonicalDubCode(raw)
		if seen[code] {
			continue
		}
		seen[code] = true
		languages = append(languages, dubAudio{Raw: raw, Language: code})
		if len(languages) == maxDubLanguages {
			break
		}
	}
	return languages
}

// dubSources resolves one row per dubbed language. It runs after the original
// rows are published and is bounded by its own budget, so a slow or absent dub
// can neither delay playback nor fail the resolve.
func (c *Client) dubSources(
	ctx context.Context,
	tmdbID int,
	mediaType string,
	season, epNum int,
	subtitles []provider.SubtitleOption,
	referer string,
) []provider.MediaSource {
	phaseCtx, cancel := context.WithTimeout(ctx, timeouts.VidgoldDub)
	defer cancel()

	languages := c.fetchDubLanguages(phaseCtx, tmdbID, mediaType, season, epNum)
	if len(languages) == 0 {
		return nil
	}

	srv, ok := dubServer()
	if !ok {
		return nil
	}

	groups := make([][]provider.MediaSource, len(languages))
	semaphore := make(chan struct{}, dubConcurrency)
	var wg sync.WaitGroup
	for i, language := range languages {
		wg.Add(1)
		go func(i int, language dubAudio) {
			defer wg.Done()
			select {
			case semaphore <- struct{}{}:
				defer func() { <-semaphore }()
			case <-phaseCtx.Done():
				return
			}
			result := c.fetchLane(phaseCtx, srv, tmdbID, mediaType, season, epNum, &language)
			if result.err != nil {
				logging.Debug("vidgold dub probe failed", "language", language.Raw, "err", result.err)
				return
			}
			if result.source == nil {
				return
			}
			if best, found := bestDubRow(c.laneSources(phaseCtx, result, subtitles, referer)); found {
				groups[i] = []provider.MediaSource{best}
			}
		}(i, language)
	}
	wg.Wait()

	var out []provider.MediaSource
	seen := make(map[string]bool, len(groups))
	for _, group := range groups {
		for _, source := range group {
			key := source.URL + "\x00" + source.Language
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, source)
		}
	}
	out = provider.FilterDirectSources(out)
	if len(out) == 0 {
		// Every probe failing is otherwise silent at debug level, which hides
		// a protocol break behind the same result as a title with no dubs.
		logging.Info("vidgold dubs advertised but none resolved",
			"advertised", len(languages), "media_type", mediaType, "tmdb_id", tmdbID)
	}
	return out
}

// dubServer returns the lane that carries dubbed audio.
func dubServer() (server, bool) {
	for _, srv := range servers {
		if srv.key == dubLaneKey {
			return srv, true
		}
	}
	return server{}, false
}

// bestDubRow keeps one row per language. A dubbed stream answers with the same
// HLS tiers as an original one, and listing every tier per language would bury
// the table; the highest tier keeps the audio choice readable.
func bestDubRow(rows []provider.MediaSource) (provider.MediaSource, bool) {
	if len(rows) == 0 {
		return provider.MediaSource{}, false
	}
	best := rows[0]
	for _, row := range rows[1:] {
		switch {
		case row.Height > best.Height:
			best = row
		case row.Height < best.Height:
			continue
		case row.Bitrate > best.Bitrate:
			best = row
		case row.Bitrate < best.Bitrate:
			continue
		case kit.IsAdaptiveQuality(row.Quality) && !kit.IsAdaptiveQuality(best.Quality):
			// Equal tier: the adaptive master adapts at playback time.
			best = row
		}
	}
	return best, true
}

// dubLabel renders the audio column text for a dubbed row from the canonical
// language, because the site's own label repeats the raw code ("ptbr dub").
func dubLabel(code string) string {
	if name := lang.Name(code); name != "" {
		return name
	}
	return strings.ToUpper(code)
}
