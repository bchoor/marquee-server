# marquee-server

The [Marquee](https://github.com/bchoor/marquee) TV app works on its own against your Stremio account. Adding marquee-server unlocks more:

- scrub pictures (BIF) for any stream
- your Emby or Jellyfin library (Plex later)
- Radarr (Sonarr later)
- TMDB and OMDb lookups, with the keys held on the server

The app talks to the server directly over plain HTTP routes; it is not a Stremio add-on. marquee-server never touches torrents, Usenet or indexers.

Status: skeleton plus library, TMDB and OMDb routes. The scrub engine is still to land; `/server.json` reports a feature `true` only when this build implements it.

## Routes

| Route | Returns |
|---|---|
| `GET /healthz` | `ok`, always open |
| `GET /server.json` | capability document |
| `GET /library/movie/{imdb}` | `{"sources":[{server,fileKey,title,url,size,resolution,hdr,audio}]}` (404 until Jellyfin or Emby is configured) |
| `GET /library/series/{imdb}/{season}/{episode}` | same shape for one episode |
| `GET /tmdb/3/...`, `GET /omdb/{imdb}.json` | cached TMDB / OMDb lookups |
| `GET /scrub/{fileKey}.bif` / `.json` | 404 until the scrub engine lands |

Library routes answer an empty list with `X-Server-Error` when the media server is down, and send `Cache-Control: private` (URLs carry the server key). Other headers: `X-Server-Cache`.

With `SERVER_TOKEN` set, send `Authorization: Bearer <token>` or prefix the path with `/k/<token>/`. Never expose the server to the internet.

## Environment

All optional. One `.env` file works for Docker, Compose and Unraid.

| Variable | Default | Notes |
|---|---|---|
| `SERVER_LISTEN` | `:8098` | |
| `SERVER_TOKEN` | unset | shared token; unset = open (LAN only) |
| `SERVER_DATA` | `/data` | |
| `JELLYFIN_URL`, `JELLYFIN_API_KEY`, `JELLYFIN_USER_ID` | unset | |
| `JELLYFIN_PUBLIC_URL` | = `JELLYFIN_URL` | base put in stream URLs |
| `EMBY_URL`, `EMBY_API_KEY`, `EMBY_USER_ID`, `EMBY_PUBLIC_URL` | unset | |
| `TMDB_TOKEN` | unset | read token or API key |
| `OMDB_KEY`, `OMDB_DAILY_STOP` | unset, `900` | |
| `SCRUB_ENABLED` | `true` | |
| `SCRUB_INTERVAL_S`, `SCRUB_WIDTH` | `10`, `320` | |
| `SCRUB_HWACCEL`, `SCRUB_DEVICE` | `auto`, `/dev/dri/renderD128` | `auto` = VAAPI if the probe passes, else software; also `vaapi`, `none` |
| `SCRUB_JOBS`, `SCRUB_HOST_CONNS`, `SCRUB_HOST_LIMITS`, `SCRUB_QUEUE`, `SCRUB_MAX_GB` | `1`, `4`, `real-debrid.com=8`, `20`, `0` | |
| `SCRUB_ALLOW_HOSTS` | unset | comma list; unset = any public host |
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

Licence: Apache-2.0 (`LICENSE`).
