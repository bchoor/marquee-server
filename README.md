# marquee-server

The [Marquee](https://github.com/bchoor/marquee) TV app works on its own against your Stremio account. Adding marquee-server unlocks more:

- scrub pictures (BIF) for any stream
- your Emby or Jellyfin library (Plex later)
- Radarr (Sonarr later)
- TMDB lookups and MDBList scores (IMDb, Rotten Tomatoes, Metacritic), with the keys held on the server
- one Trakt account for the household: curated Home rows, watchlist and watched history

The app talks to the server directly over plain HTTP routes; it is not a Stremio add-on. marquee-server never touches torrents, Usenet or indexers.

Status: skeleton plus library, TMDB and scores routes. The scrub engine is still to land; `/server.json` reports a feature `true` only when this build implements it.

## Routes

| Route | Returns |
|---|---|
| `GET /healthz` | `ok`, always open |
| `GET /server.json` | capability document |
| `GET /library/movie/{imdb}` | `{"sources":[{server,fileKey,title,url,size,resolution,hdr,audio}]}` (404 until Jellyfin or Emby is configured) |
| `GET /library/series/{imdb}/{season}/{episode}` | same shape for one episode |
| `GET /icon.png` | the app icon, for the Unraid template (always open) |
| `GET /tmdb/3/...`, `GET /omdb/{imdb}.json` | cached TMDB lookups / MDBList scores (the scores route keeps its old name for the TVs) |
| `GET /events` | server-sent events: `trakt.rows` when the Trakt rows change, `trakt.progress` when the watch state changes; a `: ping` comment every 25 s |
| `GET /trakt/status` | `{signedIn,user,pending,error}` (404 until `TRAKT_CLIENT_ID` is set) |
| `POST /trakt/signin` / `DELETE /trakt/signin` | start a device-code sign-in (`{userCode,verificationUrl,expires}`; the server polls Trakt itself) / sign out |
| `GET /trakt/rows` | `{"rows":[{title,kind,items:[{id,type,name,year,description,poster,background}]}]}`: Watchlist, the account's own lists, Recommended, Trending; rebuilt when Trakt shows activity (checked once a minute; Trakt has no webhooks) and every 6 h |
| `POST /trakt/watchlist` | `{id,type,on}` adds to or takes off the watchlist |
| `POST /trakt/watched` | `{id,type,season,episode}` marks a film or episode watched |
| `GET /trakt/progress` | the shared watch state: `playback` (paused films and episodes, percent, newest first), `watched` (ids, episodes as `tt…:season:episode`) and `spots` (where each cut was left, ms, as the TVs reported it; Trakt keeps no cut); event `trakt.progress` when it changes |
| `POST /trakt/progress` | `{id,type,season,episode,progress}` saves where it stopped (percent); `progress: 0` forgets it |
| `POST /trakt/playing` | `{id,type,season,episode,progress,state,cut,ms,durationMs}` a TV report, every 10 s while it plays and at once on `paused` or `stopped`; the server sends the spot to Trakt on a pause or a stop, and for a TV that goes quiet while `playing` (crash, power off) after 60 s; a spot Trakt refused is tried again every 15 s |
| `GET /trakt/ratings` | thumbs on films and whole shows: `{"ratings": {"tt…": "up" \| "down"}}`, from Trakt ratings (7-10 up, 1-4 down) |
| `POST /trakt/ratings` | `{id,type,thumb}` sets thumbs up (Trakt 10), down (Trakt 1), or `thumb: ""` clears the rating |
| `GET /household` / `PUT /household` | what every TV shares: `{traktClientId,traktClientSecret,mainName,profiles:[{name,avatar}],updatedAt}`; a PUT older than the held copy answers 409. The app calls Trakt itself; the server only keeps this copy for new TVs |
| `GET /dead-sources` / `POST /dead-sources` | sources marked DOWN on any TV: `{"marks":{key:{at,dead}}}` (`dead: false` is a clear; the newer wins; a week kept) |
| `GET /spots?profile=` / `POST /spots?profile=` | a profile's spot in each film or episode, per cut (`{id,cut,ms,durationMs,at}`), sent every 5 s while a TV plays; `ms: 0` forgets the title |
| `GET /scrub/{fileKey}.bif` / `.json` | scrub pictures (BIF) for a file, and the job's status. `?make=0` only asks: 404 when there are none, and no job starts |
| `PUT /scrub/{fileKey}.bif?title=&durationMs=` | a client that made the pictures itself hands the finished BIF in (at most 64 MB); a file that already has its set keeps it |
| `GET /plugins` | configured plugins and whether each is up (empty list when none) |
| `/plugins/{id}/{op}/...` | passed through to a plugin; see [docs/plugins.md](docs/plugins.md) |
| `GET /plugins/{id}/stremio/manifest.json` | the same plugin as a Stremio add-on (rows, meta, streams with DRM details) |

Library routes answer an empty list with `X-Server-Error` when the media server is down, and send `Cache-Control: private` (URLs carry the server key). Other headers: `X-Server-Cache`.

Trakt routes serve one account per app profile: no `X-Marquee-Profile` header (or `main`) is the main account; any other profile name (lower-case letters, digits, dashes) has its own sign-in, rows and progress, kept in `<SERVER_DATA>/trakt/profile-<name>.json`. (Newer apps call Trakt themselves; these routes stay for older ones.)

What the TVs share (`/household`, `/dead-sources`, `/spots`) is kept in `<SERVER_DATA>` (mode 600). The household's Trakt client secret sits there like the server's other keys, so the server belongs on the home network only (or behind `SERVER_TOKEN`). It is never logged.

With `SERVER_TOKEN` set, send `Authorization: Bearer <token>` or prefix the path with `/k/<token>/`. Never expose the server to the internet.

## Environment

All optional. One `.env` file works for Docker, Compose and Unraid.

The admin page (Settings, Integrations and Scrub pictures) can set the keys, addresses and the two `SCRUB_STREAMS`/`SCRUB_FINE` switches too. It keeps them in `<data>/settings.json` (mode 600), they win over the environment, and saving one restarts the server in place (same process id) to apply it.

| Variable | Default | Notes |
|---|---|---|
| `SERVER_LISTEN` | `:8098` | |
| `SERVER_TOKEN` | unset | shared token; unset = open (LAN only) |
| `SERVER_DATA` | `/data` | |
| `JELLYFIN_URL`, `JELLYFIN_API_KEY`, `JELLYFIN_USER_ID` | unset | |
| `JELLYFIN_PUBLIC_URL` | = `JELLYFIN_URL` | base put in stream URLs |
| `EMBY_URL`, `EMBY_API_KEY`, `EMBY_USER_ID`, `EMBY_PUBLIC_URL` | unset | |
| `TMDB_TOKEN` | unset | read token or API key |
| `MDBLIST_API_KEY`, `MDBLIST_DAILY_STOP` | unset, `900` | free key at mdblist.com Preferences: 1,000 requests a day |
| `TRAKT_CLIENT_ID`, `TRAKT_CLIENT_SECRET` | unset | from trakt.tv/oauth/applications; the secret is optional (newer apps sign in without one). The sign-in is kept in `<data>/trakt/default.json` (mode 600) |
| `SCRUB_ENABLED` | `true` | |
| `SCRUB_INTERVAL_S`, `SCRUB_WIDTH` | `10`, `320` | |
| `SCRUB_HWACCEL`, `SCRUB_DEVICE` | `auto`, `/dev/dri/renderD128` | `auto` = VAAPI if the probe passes, else software; also `vaapi`, `none` |
| `SCRUB_JOBS`, `SCRUB_HOST_CONNS`, `SCRUB_HOST_LIMITS`, `SCRUB_QUEUE`, `SCRUB_MAX_GB` | `1`, `4`, `real-debrid.com=8`, `20`, `0` | |
| `SCRUB_ALLOW_HOSTS` | unset | comma list; unset = any public host |
| `SCRUB_LAN_HOSTS` | unset | comma list of LAN hosts the server may fetch pictures from (a self-hosted add-on such as altmount), exact names only, no subdomains; every other private address stays refused |
| `SCRUB_STREAMS`, `SCRUB_FINE` | `true`, `true` | pictures for streams (not only library files); the every-`SCRUB_INTERVAL_S` set after the one-a-minute set |
| `RADARR_URL`, `RADARR_API_KEY` | unset | downloads go through Radarr; its Connect, Webhook can call `POST /radarr/webhook` so the queue updates at once |
| `MARQUEE_PLUGINS`, `MARQUEE_PLUGIN_TOKEN` | unset | content-source plugins, each its own HTTP service: `id=url,...`; see [docs/plugins.md](docs/plugins.md) and the reference [example plugin](examples/plugin-example/main.go) |
| `FFMPEG_PATH` | `/usr/lib/jellyfin-ffmpeg/ffmpeg` in the image | |

## Run

```sh
docker run -d --name marquee-server \
  --device /dev/dri \
  --group-add "$(stat -c %g /dev/dri/renderD128)" \
  -p 8098:8098 \
  -v /path/to/appdata/marquee-server:/data \
  --env-file server.env \
  ghcr.io/bchoor/marquee-server:latest

curl http://localhost:8098/server.json
```

The container runs as uid 99, gid 100 (not root). Reading `/dev/dri/renderD128` needs the host's render group, so pass `--group-add <gid>` as above (group 18 on Unraid per the spec, unverified here). Without it the start-up probe logs `hwaccel=none` and scrub falls back to software decode. The probe logs `hwaccel=vaapi` or `hwaccel=none` at start.

The image is amd64 only, built on Debian bookworm with `jellyfin-ffmpeg7` from Jellyfin's apt repository and the Intel iHD driver.

## Build

```sh
go build ./... && go vet ./...
docker build -t marquee-server .
```

## Licence

marquee-server is source-available under the [PolyForm Noncommercial License 1.0.0](LICENSE).

- Anyone may use, copy, change and share it for any noncommercial purpose: personal use, hobby projects, study, research, and use by charities, schools and public bodies.
- Commercial use is not allowed without a separate licence from the author.
- Versions published before this change stay available under Apache-2.0.
- Third-party parts keep their own licences: see [NOTICE.md](NOTICE.md).
