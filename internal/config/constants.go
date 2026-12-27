package config

const (
	MovyReferer      = "https://www.movy.sx/"
	TMDBAPIBase      = "https://api.themoviedb.org/3"
	TMDBBaseURL      = "https://www.themoviedb.org"
	TMDBImageBase    = "https://image.tmdb.org/t/p/"
	DesktopUserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/134.0.0.0 Safari/537.36"
	AndroidUAConst   = "Mozilla/5.0 (Linux; Android 6.0; Nexus 5 Build/MRA58N) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/146.0.0.0 Mobile Safari/537.36"
	AppName          = "Kari"
	OpenSubtitlesAPI = "https://api.opensubtitles.com/api/v1"
	OpenSubtitlesUA  = "kari v1.0"
	SearchAPIBase    = "https://noobsearch.broggl.farm"
	VylaAPIBase      = "https://noob.broggl.farm"
	KariClientHeader = "X-Kari-Client"
	KariClientToken  = "kari-app-v1"
	TraktAPIBase     = "https://api.trakt.tv"
	TraktAuthBase    = "https://trakt.tv"
	AniListAPIBase   = "https://graphql.anilist.co"
	AniListAuthBase  = "https://anilist.co"
	// AniListReferer is sent when downloading AniList-hosted artwork so the
	// image CDN serves the real cover instead of a hotlink placeholder.
	AniListReferer = "https://anilist.co/"

	DefaultTraktClientID       = "3638fff997ff24c5deb51646a7520bc531f5d482a30def91c238a8d2a0bd648d"
	DefaultTraktClientSecret   = "3aeb56d02d938833b0395ddd484b9c13849b0523bb32d0b0635cb9b048eed91d"
	DefaultAniListClientID     = "40882"
	DefaultAniListClientSecret = "g25ntjZ1mQeHVtHjNZeGpLyVidaA2xkMFQwsmYKu"

	// AnimeSkipAPIBase is the Anime-Skip GraphQL endpoint.
	AnimeSkipAPIBase = "https://api.anime-skip.com/graphql"
	// AnimeSkipRESTBase is the legacy Anime-Skip REST root used for OP/ED times.
	AnimeSkipRESTBase = "https://api.aniskip.com/v1"
	// GitHubAPIBase is the GitHub REST root used by the self-updater.
	GitHubAPIBase = "https://api.github.com"
	// DefaultAnimeSkipClientID is the bundled X-Client-ID for the Anime-Skip API.
	DefaultAnimeSkipClientID = "q5ZuG3MoJxy3c4dKJvpOjFIh1HFGTsrm"

	// SkipDBAPIBase is the SkipDB API base endpoint.
	SkipDBAPIBase = "https://api.skipdb.tv"
	// DefaultSkipDBAPIKey is the hardcoded API key for SkipDB.
	DefaultSkipDBAPIKey = "skdb_lBMr8tAJgeEmtebM155UK9-HscdeJDgC"

	// IntroDBAPIBase is the IntroDB API base endpoint.
	IntroDBAPIBase = "https://api.introdb.app"
	// DefaultIntroDBAPIKey is the hardcoded API key for IntroDB.
	DefaultIntroDBAPIKey = "idb_Cbx3JSk4-MLeS8iOXQGFY0hXvM06XdFs"

	// WeebCentralBase is the WeebCentral site (HTMX HTML, no API):
	// series search, full chapter listings, and chapter page images.
	// Shapes were verified live; polite throttling applies per client.
	WeebCentralBase = "https://weebcentral.com"
	// WeebCentralReferer satisfies the image CDN's hotlink protection
	// on chapter page downloads.
	WeebCentralReferer = "https://weebcentral.com/"

	// MiruroBase is the Miruro anime site (SvelteKit, no public API):
	// search, episode listings, and per-episode streams all come from
	// its __data.json endpoints. The miruro.cx host is the current
	// SvelteKit deployment while www.miruro.cx hosts the React/API v1 SPA.
	MiruroBase = "https://miruro.cx"

	// AnimetsuAPIBase is Animetsu's Anime catalog API root. Search,
	// episode listings, server discovery, and playback all ride its
	// /v2/api/anime endpoints.
	AnimetsuAPIBase = "https://api.animetsu.site"
	// AnimetsuReferer is the site origin Animetsu's API requests and
	// proxied assets expect; proxied upstream URLs also carry each
	// server's own Referer from the API response.
	AnimetsuReferer = "https://animetsu.me/"

	// AniVaultBase is the AniVault anime site (https://www.anivault.co).
	// Its /api endpoints serve Hoshika catalog search, episode metadata, and
	// the per-episode stream lanes.
	AniVaultBase = "https://www.anivault.co"
	// AniVaultReferer is sent on AniVault API requests; the site gates its
	// JSON endpoints on its own origin.
	AniVaultReferer = "https://www.anivault.co/"

	// XanimeBase is the Xanime web application (https://xanime.me).
	// Catalog, episode lists, and playback resolve through its /z2 GraphQL endpoint.
	XanimeBase = "https://xanime.me"
	// XanimeReferer is sent on Xanime API and media requests.
	XanimeReferer = "https://xanime.me/"
	// PenguBase is PenguPlay's aggregator host. Its stream resource lives under
	// a path segment carrying the bundled access token.
	PenguBase = "https://pengu.uk"
	// PenguToken is the bundled PenguPlay access token. It belongs to this
	// provider's upstream identity, so it is compiled in rather than exposed
	// as a user setting; changing it requires a provider update.
	PenguToken = "KEryOGTSr--crKpZc9l-xr0xd-NMbkVaT7JwlK8N2xc"

	// KartoonsAPIBase is the Kartoons Stremio-compatible API root. Its
	// catalog, meta, stream and subtitle resources all require the bundled
	// access token as a query parameter.
	KartoonsAPIBase = "https://api.kartoons.to/api/stremio"
	// KartoonsToken is the bundled Kartoons access token. It belongs to this
	// provider's upstream identity, so it is compiled in rather than exposed
	// as a user setting; changing it requires a provider update.
	KartoonsToken = "1_WUgMsiNP2TrHTRPElpXgWuMfYVvzIsWDssbsbQbOc"

	// CnoBase is the main web and API base for Cno (https://cno.to).
	CnoBase = "https://cno.to"
	// CnoReferer satisfies hotlink and header protection on Cno API and stream requests.
	CnoReferer = "https://cno.to/"

	// CinejoyBase is the Cinejoy web application (https://cinejoy.pk). Its
	// sealed resolution gateway and stream CDNs both key on this origin, so
	// sources carry it as their Referer and derived Origin header.
	CinejoyBase = "https://cinejoy.pk"
	// CinejoyAPIBase is Cinejoy's sealed resolution gateway. Every request is
	// an HPKE-style ECDH + AES-GCM envelope (see internal/provider/cinejoy).
	CinejoyAPIBase = "https://api2.wing.st"
	// CatflixBase is the current Catflix web application (https://catflix.mov).
	CatflixBase = "https://catflix.mov"
	// CatflixReferer satisfies the hotlink protection on Catflix stream requests.
	CatflixReferer = "https://catflix.mov/"
	// CatflixCDNBase is the current ZCDN edge for Catflix's adaptive HLS lane.
	// The site's /config.js picks any of zcdn1-3 on the cainbradylitq workers.dev
	// deployment. ZCDN and the sources API below sit behind a cap.js proof-of-work
	// (x-cap-pass).
	CatflixCDNBase = "https://zcdn1.cainbradylitq.workers.dev"
	// CatflixSourcesAPIBase is Catflix's multi-lane sources API. It lists the
	// available streaming backends and resolves each one by TMDB coordinates.
	CatflixSourcesAPIBase = "https://edge.catflix.mov"
	// CatflixCapKey is the public cap.js site key the Catflix player bundles
	// for the ZCDN and sources API gates.
	CatflixCapKey = "bf90841f73"
	// CatflixCapHashwxWASMPath is the hashwx solver module path the Catflix
	// player loads from its own site for the cap.js proof-of-work.
	CatflixCapHashwxWASMPath = "/vendor/cap-hashwx.wasm?v=1"
	// CatflixAphroditeBase is Catflix's self-hosted Aphrodite content lookup.
	// It resolves a TMDB title straight to its HLS master on the totallyacdn.fun
	// edge, independently of the ZCDN token API.
	CatflixAphroditeBase = "https://cdn.hls.lol"
	CatflixSubsBase      = "https://sub.vdrk.site"

	// VumetoBase is the Vumeto web application (https://vumeto.live). Its
	// /api catalog serves TMDB-keyed search, title, and season payloads for
	// movies, TV series, and cartoons.
	VumetoBase = "https://vumeto.live"
	// VumetoPlayerBase is Vumeto's embed player origin. Its /_player/resolve
	// endpoint returns the player's direct stream lanes; the site origin is
	// sent as the session's parentOrigin.
	VumetoPlayerBase = "https://player.vumeto.live"

	// KissBaeBase is the KissBae web application (https://kissbae.com), a
	// TMDB-keyed Asian drama and movie stream index. Its search API maps a
	// title to the slug used by watch pages, which list the embed servers.
	KissBaeBase = "https://kissbae.com"

	// FlyStreamBase is the FlyStream web application (https://flystream.net).
	// Its /api/streams endpoint resolves a TMDB title to direct HLS streams,
	// but sits behind an Anubis/DDoS-Guard challenge that plain HTTP clients
	// cannot pass; the provider reports a 403 or HTML challenge as
	// provider.ErrBlocked.
	FlyStreamBase = "https://flystream.net"

	// VidGoldPlayerBase is the embed player origin VidGold uses. The player
	// cascades over seven internal stream lanes (Aurum, Sovereign, Bullion,
	// Ingot, Nugget, Doubloon, Gilt).
	VidGoldPlayerBase = "https://player.vidgold.net"
	// VidGoldAPIBase is the embed player's JSON resolution API. Every lane is
	// addressed through it with the TMDB id plus a sources key (s1–s7). The
	// embed declares this host as window.__vlApiBase; the old API host 410s.
	VidGoldAPIBase = "https://g.vidgold.vip"

	// VidoraBase is the embed player origin for Vidora (https://vidora.ac).
	// It serves no API; the player resolves through the hls.lol lanes below
	// and only needs this origin as the hotlink Referer.
	VidoraBase = "https://vidora.ac"
	// VidoraContentBase is Vidora's Aphrodite content edge, a TMDB-keyed
	// lookup that returns a signed HLS master on the totallyacdn.cc CDN. Real
	// masters require a signed X-Az session minted by solving the athenaxo
	// proof-of-work gate.
	VidoraContentBase = "https://cdn.hls.lol"
	// VidoraStreamBase serves the Vidbox and Prism (mbox) player lanes.
	VidoraStreamBase = "https://stream.hls.lol"
	// VidoraSheguBase is Vidora's Shegu resolver, which returns a direct
	// signed HLS master for a TMDB coordinate.
	VidoraSheguBase = "https://shegu.hls.lol"
	// VidoraPalBase serves Bandit's per-server stream listing.
	VidoraPalBase = "https://pal.hls.lol"
	// VidoraSubsBase is Vidora's subtitle lookup service.
	VidoraSubsBase = "https://natsuki.hls.lol"

	// VidRiftSiteBase is the VidRift landing site used as the embed request
	// referer. VidRiftEmbedBase is the TMDB/AniList-keyed player origin that
	// serves both the embed document and its /api/source lanes.
	VidRiftSiteBase  = "https://vidrift.net"
	VidRiftEmbedBase = "https://embed.vidrift.net"

	// VideasyAPIBase is Videasy's sources API. Every lane lookup requires an
	// x-cap-pass header minted by its cap.js proof-of-work gate; the player
	// origin supplies the embed Referer and ships the hashwx WASM solver.
	VideasyAPIBase = "https://api.videasy.org"
	// VideasyPlayerBase is the embed player origin Videasy serves.
	VideasyPlayerBase = "https://player.videasy.org"
	// VideasyCapKey is the public cap.js site key the player bundles in its
	// env config; it scopes the challenge endpoint used to mint a pass.
	VideasyCapKey = "2066768323"
	// VideasyHashwxWASM is the default cap.js hashwx solver module used by the
	// player's cap widget (pinned to the cap.js wasm version it loads).
	VideasyHashwxWASM = "https://cdn.jsdelivr.net/npm/@cap.js/wasm@0.0.8/browser/hashwx.wasm"

	// AniDreamBase is the AniDream web application (https://anidream.to).
	// It is a TanStack Start SPA whose catalog, playback, and reader data
	// are served by hashed /_serverFn endpoints.
	AniDreamBase = "https://anidream.to"
	// AniDreamReferer is sent on server-function and media requests; the
	// upstream gateway keys its session on the site origin.
	AniDreamReferer = "https://anidream.to/"

	// Way2MoviesScraperBase is Way2Movies' TMDB-keyed source resolver. It only
	// answers requests carrying the site's own origin, which every call sends
	// as Origin and Referer.
	Way2MoviesScraperBase = "https://scraper.way2movies.fun"
	// Way2MoviesOrigin is the site origin the scraper authorizes.
	Way2MoviesOrigin = "https://way2movies.vip"

	// DramaHQBase is the DramaHQ site origin and API host.
	DramaHQBase = "https://dramahq.to"

	// BingrSiteBase is Bingr's current web application (https://bingr.st).
	// Its watch pages embed a short-lived sealed payload holding the streams
	// that replaced the retired shard API on api.bingr.st.
	BingrSiteBase = "https://bingr.st"
	// MovieBoxAPIBase is the primary MovieBox mobile BFF host. The MovieBox
	// frontend mirrors (movieboxonline.net, officialmoviebox.com,
	// 123moviesfree.club, netnaija.film, m2box.org, …) all share this backend.
	MovieBoxAPIBase = "https://apig.inmoviebox.com"
	// MovieBoxAPIFallback1..6 are alternate MovieBox BFF hosts used when the
	// primary host fails over.
	MovieBoxAPIFallback1 = "https://api6.aoneroom.com"
	MovieBoxAPIFallback2 = "https://api5.aoneroom.com"
	MovieBoxAPIFallback3 = "https://api4.aoneroom.com"
	MovieBoxAPIFallback4 = "https://api4sg.aoneroom.com"
	MovieBoxAPIFallback5 = "https://api3.aoneroom.com"
	MovieBoxAPIFallback6 = "https://api6sg.aoneroom.com"
	// MovieBoxGatewaySecret is the base64-encoded HMAC key MovieBox's mobile
	// gateway uses for x-tr-signature request signing.
	MovieBoxGatewaySecret = "76iRl07s0xSN9jqmEWAt79EBJZulIQIsV64FZr2O"
	// MovieBoxAppID is the gateway appid the mobile client sends on every
	// signed request.
	MovieBoxAppID = "4U01pxRu278GqCZKY9"
	// MovieBoxCertSHA256 is the pinned certificate digest mixed into the
	// X-Client-Build stamp.
	MovieBoxCertSHA256 = "03d4b741632d136bc23e2de4c6adcdb7712f1980b619c183221801730bbd0410"
	// MovieBoxBuildSalt is the salt appended to the build stamp digest.
	MovieBoxBuildSalt = "oneroom"
	// MovieBoxCaptionUserAgent is the Dalvik UA MovieBox's mobile app sends to
	// the external-captions endpoint.
	MovieBoxCaptionUserAgent = "Dalvik/2.1.0 (Linux; U; Android 13; SM-S918B Build/TP1A.220624.014)"

	// DefaultDiscordAppID is the Kari Discord application used for Rich
	// Presence. Its registered name is what users see as the activity verb
	// ("Watching Kari"); the KARI_DISCORD_APP_ID env var overrides it for
	// forks and development.
	DefaultDiscordAppID = "1560260983619059743"
	// DiscordAssetLogo and DiscordAssetPaused are Rich Presence asset keys
	// uploaded under the Discord application. Per-title posters are sent as
	// external URLs instead, so only these two app-level assets exist.
	DiscordAssetLogo   = "kari_logo"
	DiscordAssetPaused = "paused"
)

// Famelack live TV catalog endpoints. Famelack (formerly TV.Garden) publishes
// its directory as JSON from its public data host.
const (
	// FamelackDataBase is the root of Famelack's public data host.
	FamelackDataBase = "https://data.famelack.com"
	// FamelackTVChannelsURL is the complete live TV channel catalog.
	FamelackTVChannelsURL = FamelackDataBase + "/tv/categories/all.json"
	// FamelackTVCountriesURL maps ISO country codes to display names.
	FamelackTVCountriesURL = FamelackDataBase + "/tv/countries_metadata.json"
)

// SportzXBaseURL is the current SportzX live sports API host. Every endpoint
// answers with an encrypted payload that the sportzx provider decodes.
const SportzXBaseURL = "https://us.bandspx.com"

// DefaultTMDBAPIKeys are the bundled fallback keys; TMDB_API_KEY env var
// replaces the whole list when set.
var DefaultTMDBAPIKeys = []string{
	"fb7bb23f03b6994dafc674c074d01761",
	"e55425032d3d0f371fc776f302e7c09b",
	"8301a21598f8b45668d5711a814f01f6",
	"8cf43ad9c085135b9479ad5cf6bbcbda",
	"da63548086e399ffc910fbc08526df05",
	"13e53ff644a8bd4ba37b3e1044ad24f3",
	"269890f657dddf4635473cf4cf456576",
	"a2f888b27315e62e471b2d587048f32e",
	"8476a7ab80ad76f0936744df0430e67c",
	"5622cafbfe8f8cfe358a29c53e19bba0",
	"ae4bd1b6fce2a5648671bfc171d15ba4",
	"257654f35e3dff105574f97fb4b97035",
	"2f4038e83265214a0dcd6ec2eb3276f5",
	"9e43f45f94705cc8e1d5a0400d19a7b7",
	"af6887753365e14160254ac7f4345dd2",
	"06f10fc8741a672af455421c239a1ffc",
	"09ad8ace66eec34302943272db0e8d2c",
}
