# Providers — facts

> Living reference for provider behavior. Verify against code when changing a
> provider; line numbers drift. Secrets redacted: domains only, never full
> stream URLs.

## 0. Registration (single source)

- `internal/provider/defaults/defaults.go` is the only registration list.
  Current entries: `movysx, moviebox, animetsu, anivault, xanime, miruro, pengu, kartoons, catflix, cinejoy, vidgold, cno, vidora, videasy, vidrift, vumeto, kissbae, bingr, anidream, weebcentral, famelack, a11, vyla, atsu, way2movies, flystream, sportzx, dramahq` plus config-gated `jellyfin` (and user-configured Stremio addons registered at runtime).
- `jellyfin.When` gates on `JellyfinURL && JellyfinAPIKey`; a factory failure
  is logged and skipped (never fatal).
- `Registry.ProvidersForMode` filters by `Modes()` and sorts by `Priority`
  lower-first. `Registry.PlanForMode` builds the `RoutePlan` used by services
  (no hand-maintained route table).

Declared modes/priorities (see each provider's `Modes()`):

| mode | providers (priority) | notes |
| --- | --- | --- |
| anime | animetsu P2, anivault P2, xanime P2, miruro P2, anidream P2, vidrift P2, dramahq P2 | AniList-keyed anime providers support cross-provider resolution by AniList/TMDB ids where available |
| movies/tv/cartoon | movysx P2, moviebox P2, pengu P2, kartoons P2, catflix P2, cinejoy P2, cno P2, vidgold P2, vidora P2, videasy P2, vidrift P2, vumeto P2, kissbae P2, bingr P2, way2movies P2, flystream P2, dramahq P2, a11 P10, vyla P15 | TMDB-keyed providers resolve by TMDB id; cartoon search also uses TMDB genre-16 filtering in streambase-backed providers |
| live | famelack P2 (live TV), pengu P2 (sports/events + channels), sportzx P3 (sports events/channels) | live results carry `Live`/`StartsAt`/`Group` metadata |
| reading (internal mode `manga`) | weebcentral P1, anidream P2, atsu P2 | manga/reading providers implement `MangaSource` |
| jellyfin | jellyfin P1 | enabled only when Jellyfin URL+API key are configured |

## 1. Current routing

### Search: parallel-merge with fast-return grace (all modes)

- TUI entry `tui/update_selection.go:178-202` → `MediaService.Search`;
  history resume reuses it (`update_history.go:208,214,223`).
- `service/media_service.go:38-45`: `ProvidersForMode(mode)`, overall
  `12s` timeout. One goroutine per provider (`54-60`), buffered chan.
- Collect loop (`66-84`): on first `err==nil && len>0` sets 1.5s grace
  timer; exits on grace expiry or `ctx.Done()`. Not first-wins; waits for
  stragglers up to 1.5s after first success, else full 12s.
- Merge/order/dedupe (`91-112`): iterate providers in priority order, stamp
  `r.Provider`; dedupe key `Type:TrimSpace(ID)`, empty ID never deduped.
- Fallback triggers (`114-133`): `len==0` → `ctx.Err()` if deadline;
  all `ErrNoResults` → `ErrNoResults`; else first warning as error.
  Missing entries (no send before deadline) become `"TIMED OUT"` warnings
  (`93-99`) but break `allNoResults` (treated as failure, not empty).
- Manga search stays on generic `MediaService` (`manga_service.go:16-18`).
- Bug facts: no per-provider timeout (shared 12s ctx); a single hung
  provider holds the collect loop until overall deadline when nobody
  succeeds; slow provider delays results up to 1.5s grace even when first
  results are usable; timeout warnings are strings, not typed, and the UI
  cannot distinguish timeout vs error without parsing.

### Items (episodes): single-origin, no fan-out

- `service/media_service.go:141-164`: overall `45s`,
  `ProviderByNameForMode(series.Provider)`; miss → user-facing
  "unavailable in %s mode" error. Audio filter `matchesAudioMode`
  (`169-184`): empty matches all, prefix-normalized sub/dub.
- Movies/live bypass: `tui/update_selection.go:42` synthesizes
  `Episode{ID: series.ID}` when `MediaType==movie|live` and
  `!RequiresEpisodeListForMovies(provider)`. Default false
  (`registry.go:154-167`); true for the AniList-keyed anime providers
  (`miruro/client.go`, `anidream/client.go`).
  Movie/TV providers resolve directly.

### Sources: parallel-merge all mode providers + progressive snapshots

- TUI `update_selection.go:221-255`: outer `60s` ctx, progressive
  `onResult → resolveChan`; calls `MediaService.Resolve`.
- Service `media_service.go:188-196`: `ProvidersForMode(mode)`, overall
  `45s`. `errgroup` fan-out (`236-331`).
- Cross-provider ID (`241-263`): other-provider uses `series.TMDBID` if
  `>0`, else anime reuses `series.ID`, else skips provider silently.
  `tmdbID = series.TMDBID || episode.TMDBID || Atoi(series.ID)`.
  Cross-provider resolution relies on shared IDs (TMDB/AniList) carried on
  results; providers keep their own native IDs for same-provider flows.
- Streaming providers implement `StreamingProvider` and publish incremental
  source batches through `ResolveStream`; other providers go through
  `ResolveSource` wrapped as a 1-item chan.
- Aggregator (`350-447`): stamps `Resolver`; dedupes playback by
  `TrimSpace+TrimSuffix("/")` URL (query significant, `427-447`); subs
  dedupe by `sub.URL`, label `LangName(DisplayName)` (`383-396`).
- Sort (`403-425`, provider-specific branching — see §6): movysx top,
  then `SourceQuality` desc, then registry priority. TUI mirrors it
  (`playback_helpers.go:63-73`, `update_results.go:572,588`).
- Failure (`333-347`): zero sources → `ctx.Err()` or joined failure
  strings or `ErrNoSources`. Failures are strings; ranking later reads
  `FailedProviders map[string]time.Time` but resolve does not feed it.

### Reading: merged catalog + sequential cross-source fallback

- `service/manga_service.go:28-40` capability assert, no name switch.
- `FetchChapters 30s` (`43-59`), `FetchPages 30s` (`170-183`).
- `ResolveReadableChapter 60s` overall (`78-152`): own chapters →
  `findChapterNumber` match; loop `ProvidersForMode(ModeManga)` priority
  order with per-call `15s` search / `20s` chapters / `20s` pages;
  cap 3 titles; first `len(pages)>0` wins; else `ErrNoSources`.
- TUI `update_manga.go`: `chaptersCmd 65-73`, `pagesCmd 174-182`,
  `fallbackCmd 245-253`; `ErrNoSources` → auto-advance 3 then one
  cross-source try (`198-218`); page fetch `45s` (`373-375`).

### Timeouts (overall vs per-provider)

- Service: search `12s`+1.5s grace, episodes `45s`, resolve `45s`
  (`media_service.go:44,142,195`).
- Manga: `60s` overall + `15s/20s/20s` per-call (`manga_service.go:78-152`);
  direct chapters/pages `30s` each.
- TUI wrappers: resolve `60s` (`update_selection.go:227`), subtitles
  `30s`, reader page `45s` (`update_manga.go:373`).
- No per-provider search/source deadline; per-provider HTTP inherits the
  shared ctx and relies on `httpclient` 15s timeout (`httpclient.go:18`).

## 2. Identity mapping

- Search→episodes: same `SearchResult.ID` back into originating provider's
  `FetchEpisodes` (`media_service.go:152`). No translation.
- Search→sources cross-provider (`media_service.go:241-263`): TMDB ID when
  present; anime falls back to raw `series.ID` (AniList numeric ID reused
  across miruro/anidream); others skip. No title-based resolution;
  no confidence score; no cache.
- Absolute vs seasonal: anime episode `ID` encodes
  `watch/<server>/<anilistID>/<sub|dub>/<number>`; `kit.ParseHandle`
  (`kit/kit.go:46-74`) parses 5/4/3-part forms. Number is the provider's
  episode number, passed through as `Episode.Episode`. No absolute↔seasonal
  conversion at edges; One Piece-style absolute numbering works only
  because all three anime providers share the AniList numbering.
- Sub/dub availability: Miruro's catalog carries `episode_counts`
  (`raw/sub/dub`) per title. Its `FetchEpisodes` emits sub rows for the
  first `sub` episodes and dub rows for the first `dub` episodes, and it is
  the `EpisodeAvailabilitySource` the service uses for audio selection.
  `FetchAvailableEpisodes` in the service falls back to ordinary rosters
  when no availability source answers, so a dead catalog never produces a
  false "no dub available".
- External IDs for skip/scrabble/subtitles/posters — per-package
  re-derivation, no shared `ExternalIDs`:
  - Skip: `aniskip` needs MAL ID (`aniskip/resolver.go:GetMALID`), `animeskip`
    needs AniList ID (`animeskip/client.go:GetTimestamps`); callers derive
    from title strings per call site.
  - Scrobble: `service/scrobble_service.go` + `scrobble/trakt.go`,
    `scrobble/anilist.go` derive from `series.TMDBID`/title per call.
  - Subtitles: `service/subtitle_service.go:37-257` tries provider subs
    then OpenSubtitles by title text.
  - Posters: `poster/` TMDB by `TMDBID`, AniList by title; `SearchResult`
    carries `TMDBID int` (`provider.go:75`) and `CoverURL/CoverReferer`
    stamped by provider only when catalog ships art (weebcentral)
    (`provider.go:76-85`).
- Gap: no lazy cached `ExternalIDs{anilist,mal,tmdb,imdb}` on Title; every
  consumer re-derives; no `Mapper.Resolve` with threshold.

## 3. Field mapping

Unified shapes: `provider.SearchResult` (`provider.go:64-97`),
`provider.Episode` (`101-111`), `provider.MediaSource` (`116-138`),
`MangaChapter/Page` (`143-167`);

| provider | raw → unified | gaps / inconsistencies |
| --- | --- | --- |
| anidream | TanStack Start `/_serverFn/<hash>` calls carrying a Seroval `payload`; AniList-keyed browse/episodes/playback plus manga/light-novel chapters/pages; sub/dub handles `watch/anidream/<anilistID>/<audio>/<ep>`; signed multi-bitrate HLS, soft subtitles, chapter-derived skip times | playback servers 2 and 1 are both queried and their unique streams merged (never stop at the first server); search capped at 25; server-function hashes are bundle-specific and must be refreshed after an AniDream deploy; light novels share the manga reader; quality fixed `Auto`; empty episode audio flags fall back to sub |
| movysx | search/items delegate to `streambase.Base` (TMDB); resolve `?tmdb=&type=movie\|tv&s=&e=` JSON `{sources[],audio[],subtitles[]}` → `MediaSource{URL,Quality raw,Referer movy.sx,Type declared-first (hls/mp4/dash/auto)}`; `audio[]` dubbed rows append as `Language`-tagged sources (`Auto (Hindi)`); 504 → `ErrTimeout` | quality raw upstream; main rows untagged, dubbed rows ISO (`hi`, `und` kept); subtitles ISO via `lang.Normalize`; no size; key-pool rotation in streambase (`isAuthError 401/429`); city-mirror copies collapsed by a bounded HLS manifest fingerprint (first 256 EXTINF durations + sequence/target headers, 32 KiB cap) so unreadable manifests stay visible as extra rows |
| weebcentral | HTMX scrape `weebcentral.com`; search ≤25; chapters from series page + `chapter-select` merge; pages `pageImgSrcRe`; `MangaPage{URL,Referer: site, UserAgent: DesktopUA}` | `FetchEpisodes/ResolveSource` return sentinels (correct for Reader); chapter numbers strings (`"10.5"`); year/genres scraped (`yearRe`, `seriesTitleRe`); throttle 300ms mutex (`client.go:89-103`) |
| jellyfin | `X-Emby-Token` `authGET`; library cached 5m (`library.go:20`), `maxSearchResults 50`; `rankLibrary/matchScore/hasWordPrefix/containsAllWords/isSubsequence`; resolve synthetic `/Videos/{id}/stream?static=true&api_key=` `Type mp4 Quality "Jellyfin"` (`client.go:237-239`) | quality fixed string; no audio/subtitle langs from server yet; search falls back to `searchHints` when cache misses |
| catflix | TMDB base for search/items + ZCDN edge (zcdn1.cainbradylitq.workers.dev) multi-tier HLS (4K, 1080p, 720p, 480p, Auto) + Aphrodite self-hosted content edge (cdn.hls.lol `/content/movie/{tmdb}` and `/content/tv/{tmdb}/{season}/{episode}` → totallyacdn.fun master, signed with the X-Az session minted by `/content/index`) + every lane advertised by the sources API (edge.catflix.mov) + Granite (sub.vdrk.site) subtitles | parallel ZCDN + Aphrodite + per-lane fan-out; Aphrodite and lane tiers are tagged with their `backend` and an `Auto (<Backend>)` master; a single-rendition lane keeps its own declared `label` (canonicalized through the shared height→label mapping) instead of an adaptive row; one failing lane, ZCDN, or Aphrodite never fails resolution; mpv plays directly; Referer hotlink protection; the ZCDN and sources lanes require an x-cap-pass minted by the shared cap.js solver (hashwx WASM plus browser instrumentation); the Aphrodite edge uses its signed X-Az session gate (channel `z`, `/content/index` mint, server-clock offset from `now`) |
| vidora | TMDB base for search/items (via `streambase`) + the Vidora player's own lanes: Aphrodite content edge (`cdn.hls.lol` `/content/movie/{tmdb}` and `/content/tv/{tmdb}/{season}/{episode}` → totallyacdn.fun master, signed with the X-Az session minted by `/content/index`), Shegu resolver (`shegu.hls.lol` `/resolve/...`), Vidbox and Prism/mbox (`stream.hls.lol` `/vidbox` and `/mbox`), Bandit's listing (`pal.hls.lol` `/bandit/streams`), and subtitle lookup (`natsuki.hls.lol` `/subs`); movies/TV/cartoon | lanes are queried in parallel under the shared lane budget and tagged with their `backend`; Moscow's `ms_` token, Lightspeed's session-bound source, and the separate resolve/dash/it endpoints are skipped because they cannot yield an address mpv can open on its own; Aphrodite mints a signed X-Az session once and signs content lookups with current server-aligned timestamps, refreshing on 401; it answers `found:true` with a playable master for unknown TMDB ids, so a row is accepted only when the response also carries a display `title`; the short stand-in clip (about a minute, no audio renditions) is still detected by playlist duration and skipped in favour of another lane as a safety net; Prism tracks are typed from their declared `kind` (every lane host contains "hls") and DASH rows force the lavf dash demuxer because the lane URL is extensionless; Prism's audio `lang`/`mode` fill `AudioLabel`/`Language` so same-resolution rows stay distinguishable; subtitles deduped per normalized language; every lane and subtitle request carries the site Referer because the hls.lol hosts reject bare requests; one dead lane never fails resolution; mpv plays directly |
| pengu | TMDB base for search/items (via `streambase`) + PenguPlay's Stremio-shaped resources (`pengu.uk/<config>/stream/{movie\|series}/tmdb:<id>[:<season>:<episode>].json`, live from `<config>/stream/tv/pp-live:…`); movies, series and cartoons key by TMDB id, live results by the catalog item id | the access token is compiled in as this provider's upstream identity, never a user setting; the share-link path is a JSON configuration object, so Kari enables `source_live-sports` and pins every source/quality/audio toggle itself (`config.go`) instead of inheriting saved addon settings; live `Search` reads the manifest's `pp-live-*` catalogs in parallel, dedupes repeated events, caches the snapshot for 90s, maps event kickoffs to Kari's Live now/Upcoming sections and PenguTV/24-7 feeds to `Group: Channel`; rows without a `url` are promotional and skipped; the quality/container come from the lane's metadata line and filename hint (4K/HLS/MP4/MKV) with inline subtitles normalized by language; live lanes are probed with `LiveStreamVerifier`; every play URL redirects to PenguPlay's own signed direct file, so no Referer or browser headers are needed; mpv plays directly |
| kartoons | TMDB base for search/items (via `streambase`) + Kartoons' Stremio-compatible API (`/catalog/{movie\|series}/kartoons_{movies\|shows}/search=...`, `/meta/{movie\|series}/{kartoons:...}`, `/stream/{movie\|series}/{kartoons:...}`); the bundled access token is compiled in and sent as the `token` query parameter; catalog items use TMDB posters/titles but `kartoons:...` ids; TMDB ids are mapped by fetching the TMDB title/year/poster, searching the Kartoons catalog with prefix-stripped title fallbacks, matching poster/title/year, and caching the Kartoons item; series episodes are matched by season/episode from the Kartoons meta videos; streams are proxied HLS masters | stream URLs reject non-browser user agents with 403, so every source carries `DesktopUserAgent`; subtitles are normalized via `lang.Normalize`; title matching prefers an exact TMDB poster file and rejects conflicting years; mpv plays the proxy HLS directly with the desktop UA |
| videasy | TMDB base for search/items (via `streambase`) + Videasy's cap-gated `/sources` listing and per-lane `/sources/{name}` API; movie/TV ids remain TMDB ids; cap.js challenges are answered with the bundled hashwx WASM solver and instrumentation result, then the redeemed pass is cached until near expiry; every advertised lane is queried concurrently and HLS/MP4 rows are emitted with lane backend, player Referer, and desktop UA | a 401/403 invalidates the cached pass and retries once; one failing lane does not discard other lane results; Videasy's self-hosted library lane is omitted because it requires in-browser segment decryption; upstream does not tag stream audio language, so no audio-language capability is declared; mpv plays directly |
| moviebox | MovieBox's signed mobile BFF JSON API (`wefeed-mobile-bff`): `search/v2`, `season-info`, `play-info/v2` (legacy `play-info` fallback), `resource/v2` mirrors and `get-ext-captions`; requests carry the mobile app's HMAC `x-tr-signature` and a guest token from `visitor-login`; streams are direct DASH/MP4/HLS with `signCookie` forwarded as `CookieHeader` | primary host plus six `aoneroom` fallback hosts; guest token refreshes once on 401/403; placeholder clips (`notice.mp4`, `/other/` hashes) and dummy captions are filtered; DASH and extensionless HLS rows force lavf demuxer args; TMDB-keyed selections (small numeric ids) are mapped by fetching the TMDB title/year with the shared key pool, searching MovieBox with prefix-stripped title fallbacks, matching year/title, and caching the MovieBox subject id; native subject ids pass through; movies resolve directly; mpv plays directly |
| vumeto | Vumeto's own `/api` for TMDB-keyed search (`/api/search`), title seasons (`/api/title`) and episodes (`/api/season`); movies/TV/cartoons resolve through the embed player's `/_player/resolve` using a session token minted with each embed document, keeping only its direct HLS/mp4 lanes and sidecar subtitles | player-relative relay URLs (`/media/...`) are dropped because they need the iframe session; the HLS lanes address video segments with `.png` names, so every HLS row carries the lavf `extension_picky=0,allowed_segment_extensions=ALL` demuxer option or mpv fails on the first segment; media IDs stay TMDB-keyed; anime is intentionally not supported because its MegaPlay links duplicate miruro's |
| kissbae | TMDB base for search/items + KissBae's `/api/search?q=` slug lookup and `/watch/{slug}` server-rendered server list (HTML/RSC scraping); every supported embed is resolved and merged in page order — Vidozen (`window.VZ` signed HLS + WebVTT), VidBolt (token-gated `/api/resolve`, subtitle playlists expanded to direct VTT, HEVC omitted so the master keeps best variants), VidZen (`apiToken` + `/api/sources` across all servers, direct `rawUrl` HLS/MP4), VidLy (page token + encrypted `/api/sources` `v1.*` payload), VidLux (`requestToken` + encrypted `/api/extract/{server}` AES-GCM payload across all servers); movies/TV | all embeds and all VidZen/VidLux servers are scanned and unique streams merged, with failed embeds logged and skipped; only season 1 exists on KissBae (later seasons return `ErrNoSources` and episode lists drop them); watch pages redirect missing episodes to episode 1, so a mismatched `initialEpisodeNumber` reports no sources instead of playing the wrong episode; Vidozen/VidZen/VidLy streams are direct, VidBolt carries site Referer with origin suppressed, VidLux may return provider-proxy URLs; unresolved hosts (VidLink/2Embed/Smashy/VidNest/VidSync/K-Drama/CineSrc/VidZee/Zoryva and dead/anti-bot embeds) are skipped |
| flystream | TMDB base for search/items + FlyStream JSON `/api/streams` lookup (`type`, `viewerId`, `title`, `tmdbId`, season/episode; TMDB title lookup is best-effort); relative stream paths qualified against the site origin, qualities normalized, the site's `name`/`title` plus `sourceBucket` (`S1`…) carried as backend; the API returns no subtitle or audio-language fields, so no subtitle rows or `AudioLanguagesSource` are declared; movies/TV/cartoon | FlyStream protects `/api/streams` and its HLS origins with Anubis/DDoS-Guard challenge sessions, so plain HTTP resolution receives 403 or an HTML challenge and reports `ErrBlocked`; playback streams are session-cookie locked and the provider returns the site Referer/desktop UA with Origin suppressed; external subtitle lookup remains Kari's generic subtitle flow |
| vidrift | VidRift's embed page (`embed.vidrift.net/embed/...`) supplies the playback token and baked lanes; movies/TV fan out over the Orion/Vela/Atlas/Titan/Lyra lanes, anime uses only its AniList sub or dub lane via `/api/source` | the stream hosts reject any request without a `Sec-Fetch-*` header (403 even on fresh signed URLs), so every source carries `Sec-Fetch-Site: same-origin` as an extra header for mpv; TMDB and AniList ids are both numeric, so a per-episode `watch/...` handle or audio tag marks an AniList resolve; anime falls back are rejected so a sub/dub request never plays the wrong track |
| cinejoy | TMDB base for search/items + sealed gateway (api2.wing.st) over every lane the `/servers` listing advertises (Light, Sirius, Nebula, Polaris), each expanded into HLS quality tiers plus a master row; captions from the lane CDN | resolution is an ECDH P-256 + AES-GCM envelope (`HKDF` directions `c2s`/`s2c`, per-request ephemeral key, AAD binds version/key id/direction), POSTed to `/g` with a path of `/<lane>/<movie\|series>`; `/servers` is a plain JSON listing whose 4K-flagged lanes are queried first; a listing failure falls back to the known lane set; lanes ship results as they answer and one failing lane never fails the resolution; stream `type` selects hls/mp4 rows and unknown containers are dropped; self-contained tier URLs are published directly, while tiers with a separate `AUDIO` rendition are video-only so the master is published instead, labelled with its highest tier's resolution (mpv launches with `--hls-bitrate=max`, so the master really plays that tier with audio); a 4K claim backed by an H.264 level below 5.1 is clamped so fake 4K rows cannot outrank the real HEVC 4K lanes; declared peak bitrate is carried on each source so ranking prefers the higher-bitrate 4K; captions need the site `Origin` (a bare request 404s) so every subtitle option carries the referer; mpv plays directly |
| cno | TMDB base for search/items + site source listing (`/api/movie/{tmdb}` or `/api/tv/{tmdb}/episode/{season}/{episode}`), which advertises the current direct HLS path; HLS master expanded into quality tiers; OpenSubtitles WebVTT via `/api/subs/list/...` + `/api/subs/file/...` | every advertised HLS lane and the known server families 18–23 are probed in parallel, and their unique tiers are merged, because the listing names only one family and that family can be missing a title the others host; the HLS URL and its version query are read from the listing instead of hardcoded, so site-side path changes need no provider edit; the HLS nodes additionally require a same-origin `Sec-Fetch-Site` header — without it every advertised master answers 404 "Not on this server"; embed sources in the listing are ignored (not direct streams); tier `Height`/`Bitrate` come from the parsed manifest and `Backend` from the lane label; subtitles deduped by normalized language and carry the site referer; mpv plays directly; cno's HLS families currently answer "Not on this server" for most titles, so embeds are the site's working lane and are not yet resolved |
| vidgold | TMDB base for search/items + the embed player's JSON API (g.vidgold.vip) fan-out over the seven lanes VidGold's player shows: Aurum `s1`, Sovereign `s4`, Bullion `s2`, Ingot `s3`, Nugget `s5`, Doubloon `s7`, Gilt `s6`; HLS masters and HLS `qualities` entries are expanded per tier (including 4K/2160p) plus an `Auto` row; MP4 quality entries pass through; merged subtitles normalized via `lang.Normalize`; dubbed audio comes from the player's own protocol — a `/vd/v1/<key>/langs` lookup names the title's dubs, then the Ingot lane is asked again with `hevc=1&audio=<code>` (the player adds `audio` only to an Ingot request that already carries `hevc=1`, so dubs are bound to HEVC renditions) and its reply counts only when `source.audio` matches, producing one row per dub tagged with that language (`esla`→`es`, `ptbr`→`pt`); `AudioLanguagesSource` declares those codes so settings can filter them | the API is the same backend family as the former VidQueen/SweetFox integration, but `Sec-Ch-Ua` is mandatory — without it every lane answers an all-null payload; each lane is probed in parallel with browser headers (`Origin`/`Referer` player embed, `Sec-Ch-Ua`) and its own 14s cap, playlist probes are capped at 256 KiB and 7s; missing lanes are skipped, s1/s3 duplicates deduped by URL; dubbed rows are published as a second batch after the original rows, under a fixed 9s best-effort budget, so a slow or absent dub never delays playback; mpv plays directly |
| streambase | TMDB multi-search + details + `errgroup` seasons sem 5 (`base.go:35-472`); key rotation `NextKey/MarkFailed` on 401/429 | movie → synthetic single episode; cartoon filter genre 16; `reEpisodeNum/reSeasonNum` package regexps (`base.go:28-29`) |

All HLS sources are enriched centrally in
`internal/service/audio_manifest.go` (called from `media_service_resolve.go`):
one bounded parallel playlist probe per batch carries each source's declared
peak `Bitrate`, relabels adaptive `Auto`/`Master` rows with the highest credible
tier from the master (`kit.QualityLabelFromHeight`, `kit.CredibleHeight`), and
drops explicit tier rows shadowed by a relabeled master. Live-mode sources keep
their adaptive label; unreadable masters keep `Auto`. Providers no longer need
to parse masters themselves for this, and cinejoy/vidgold/catflix share the
same height-to-label helper.

Normalization gaps (repo-wide): quality strings mix heights (`1080p`),
labels (`FHD`, `Auto`, `4K [TAG] (Hindi)`), dims; languages mix ISO
(`hi`), names (`Hindi`), display (`Hindi, English`); `SourceTypeHLS/M3U8/MP4`
emitted by ext check per provider, not one helper; dub/sub from
handle/episode audio tag, not canonicalized; dedupe by exact URL (+trailing
slash trim) in `media_service.go:427-447`; no canonical `Name/Alias`
beyond `Registry.DisplayName`; headers derived per provider, not via a
single `Headers()` (legacy `MediaSource` has fields; new `media.Source`
has `Headers()` in `media/media.go:65-82` but providers don't emit it).
Live: `SearchResult{Live,StartsAt,Group}` (`provider.go:92-96`) + media
`Title{Live,StartsAt,Group}` (`media.go:22-29`); no schedule text in Year
by contract, but must verify live parsing.

## 4. Error taxonomy actually used

Sentinels `internal/provider/errors.go:9-16`: `ErrNoResults, ErrNoEpisodes,
ErrNoSources, ErrNotFound, ErrAuthRequired, ErrRateLimited`.
`HTTPError{Code,URL}` (`19-42`) implements `StatusCodedError`
(`provider.go:293-295`).

- Providers: `fmt.Errorf("<pkg> <op>: …: %w")` + sentinels + `&HTTPError{}`
  on non-200. `kit.FetchFirst` maps 404→`ErrNotFound`, else `HTTPError`,
  empty→`ErrNoSources` (`kit/kit.go:99-140`). Anidream maps 429 to
  `ErrRateLimited` (`anidream/client.go:511`); `ErrAuthRequired` is reserved
  for sign-in walls.
- Service: `Search` empty→`ErrNoResults` or first warning string
  (`media_service.go:114-133`); `Resolve` zero sources→`ctx.Err()` or joined
  failure strings or `ErrNoSources` (`333-347`).
- Missing kinds: no `Blocked(403/challenge)`, `Timeout`, or
  `UpstreamChanged` (structure-missing) types; parse failures
  (`json.Decode`, HTML regex misses) surface as wrapped decode errors or —
  worse — empty slices that callers turn into `ErrNoResults/ErrNoSources`,
  masquerading as "no results". No redacted-hint convention.
- Expected fan-out failures log at Debug (`CODEBASE.md §7`); resolve
  all-fail logs Warn with joined strings.

## 5. HTTP client facts

- One shared client: `internal/httpclient/httpclient.go:22-69`.
  `New()` everywhere (`miruro`, `anidream`, `movysx`,
  `weebcentral`, `jellyfin`, `streambase`);
  `NewWithUserAgent` for most providers (catflix, cinejoy, vidgold,
  cno, streambase); the timeout variant for atsu and famelack.
  No `&http.Client{}` in provider tree; sole raw client is aria2 local RPC
  (`downloader/aria2_rpc.go:31`, sanctioned non-idempotent).
- Transport: `MaxIdleConns 100`, `MaxIdleConnsPerHost 16`
  (`httpclient.go:56-57`); `IdleConnTimeout 90s`; HTTP/2 + gzip default
  (no code sets `Accept-Encoding` manually — verified by grep); keep-alive
  on; resilient DNS dialer (system first, public fallback, TCP-preferring;
  Android always public) (`112-163`); dial `30s`/keepalive `30s`.
- Retries: `retryablehttp`, `RetryMax 2`, `200–1500ms` backoff
  (`44-46`); retries idempotent GETs via standard client; local aria2
  excluded. Worst case per call ≈ `timeout 15s` (whole-client timeout
  bounds retries) — but service ctx (12s/45s) usually fires first.
  429 `Retry-After` honored by retryablehttp defaults.
- Per-host concurrency: no semaphore today (task cap 4 missing); transport
  allows 16 idle/host. UA: `DesktopUserAgent` is injected by the shared
  `NewWithUserAgent` clients most providers build; `KariClientHeader` is
  injected on all (`79-83`) for broggl-farm challenge bypass.
- Body limits: none — `json.Decode`/`io.ReadAll` unbounded in
  `kit.FetchFirst`, provider clients, streambase. No `io.LimitReader` cap
  (task wants 8 MB).
- Regexp compilation: package-level `var` only — weebcentral 7
  (`client.go:137,219,235,274,318,321,421`), streambase 2 (`base.go:28-29`),
  ranking 11
  (`ranking.go:45-57`). Anime providers/kit/jellyfin compile none per call.
- Bubble Tea Update: no direct provider call found in Update paths —
  `update_selection.go:178-255` and `update_manga.go:65-253` issue `tea.Cmd`
  closures that call services off the UI thread; `resolveChan/downloadChan`
  bridge (`CODEBASE.md §10`). `FetchFirst` sequential `Do+ReadAll` loop
  runs inside those cmds, not in Update itself. Verify with grep for
  `.Search(/.ResolveSource(/FetchEpisodes(` under `internal/tui` — only
  inside `*Cmd` constructors.

## 6. Provider-specific branching (must go)

- `service/media_service.go:406-416`: sort prefers movysx — name switches
  in generic service.
- `tui/playback_helpers.go:63-73` `movyFirst` re-partitions movysx on top
  (comment admits mirroring service); `update_results.go:572,588` comments.
- Capability/mode branches that stay (not name branches):
  `update_selection.go:34,42`, `content_mode.go:59-64`,
  `view_layout.go:810` jellyfin note, `update_settings.go:608-624`.
- `staticcheck` baseline: 1 hit —
  `tui/view_layout.go:816:14 SA4010 append never used` (pre-existing).

## 7. Operating rules (enforced in code)

- Routing comes from `Registry.PlanForMode` (`internal/provider/route_plan.go`):
  routes are built from registered mode priorities and declared capabilities
  (search/playback fan-out, manga fallback). Registry, MediaService and the TUI
  consume the plan; no hand-maintained provider-name route table and no
  provider-name switches in service or TUI. Sort preference is data
  (`BoostRank`/`PreferredResolvers`), not a code branch.
- Idempotent loads: one media pipeline at a time. `guardLoad`
  (`internal/tui/load_guard.go`) refuses a new user-initiated load
  while anything runs, naming what runs ("Please wait — resolving
  streams"). Completion chains (autoplay, auto-advance, history steps)
  arrive settled and never hit the guard.
- Play readiness: preview enter starts playback once the first source
  AND the first subtitle are in (or subtitles are off/settled). Until
  then enter reports "Resolving playback streams…" /
  "Loading subtitles…".
- Partial results ship with the failed-provider list
  (`MediaService.LastFailures`, fed by the health breaker: 3 failures
  in 5 min → 2 min break, lone routes never skipped). Preview shows
  "N of M providers · K found" live and "✗ X timed out · r retry".
- Display names the backend, not the aggregator: the `[Tag]` in the
  quality label (`sourceBackendName`), falling back to the registry
  alias. Live mode never opens the now-playing screen (no
  position/duration exists); playback stays on preview with
  "● playing — x to stop".
- Posters: w500 source, memory + disk caches, prefetch at resolve
  start; the column never collapses — "loading image…" /
  "no image found" placeholders (Kitty slot cleanup preserved).
- HTTP: shared client, per-host cap 4, GET-only retries with
  Retry-After, 8 MB JSON/HTML body cap (`ReadCapped`), stable desktop
  UA, no manual Accept-Encoding. No ResponseHeaderTimeout: broggl-farm
  header waits routinely exceed 10s; the client (15s) and service
  deadlines bound calls instead.
- Error taxonomy: `*ProviderError{Provider, Stage, Kind, Hint}`
  (`errors.go`); `errors.Is` against the old sentinels still works.
  Parse drift is `UpstreamChanged` with a redacted hint — never
  "no results".
- Field normalization lives in `provider/kit/normalize.go`; identity
  in-memory, with
  `ExternalIDs` on the title and canonical `EpisodeKey`.

## 8. How to fix a provider / add a provider (current)

- Fix: point `NewClientWithBaseURL` (or the provider's base constructor) at an
  `httptest` fake or re-record live; run `go test ./internal/provider/<name>/…`;
  live path `go test -tags live ./tests/live -run 'TestProviderPipeline/<mode>/<name>'`.
  Offline harness: `internal/provider/providertest` (redacting replay,
  scripted Fake, `Run` contract suite, Chaos transport). Reference rollout:
  `internal/provider/jellyfin/contract_fixture_test.go` (fake API).
  Playability: 1 KB probes (HLS chain or MP4 range; TS 0x47 / ftyp / EBML /
  EXT-X-KEY accepted), domains only in reports.
- Add: constants in `config/constants.go`, package under
  `internal/provider/<name>/` with private API types + `Provider` (+
  optional capabilities: `EpisodeSource`/`MangaSource`/`AudioLanguagesSource`/
  `MovieEpisodeFlow`/`FeatureSource`/`StreamingProvider`/`Presenter`, with
  compile-time guards), one `Descriptor` in `internal/provider/defaults/defaults.go`,
  plus fixtures + `providertest.Run`. Registry/TUI pick it up; verify with
  `go vet ./... && go build ./... && staticcheck ./... && golangci-lint run --allow-parallel-runners ./... && go test ./...`.
