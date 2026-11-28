# marquee-glue

Self-hosted HTTP server that [Marquee](https://github.com/bchoor/marquee) calls for everything that is not "play this URL": scrub pictures (BIF) for any stream, your Jellyfin/Emby library as a Stremio `stream` add-on, and TMDB/OMDb lookups with server-held keys. It speaks the Stremio add-on protocol where it fits and plain routes elsewhere.

Status: step 1 (skeleton). Working now: `/healthz`, `/glue.json`, auth, CORS, start-up probes. Scrub, library and metadata routes arrive in later steps; `/glue.json` reports a feature `true` only when this build implements it.

## Routes (step 1)

| Route | Returns |
|---|---|
| `GET /healthz` | `ok`, always open |
| `GET /glue.json` | capability document |
| `GET /manifest.json` | Stremio manifest stub (404 until Jellyfin or Emby is configured) |
| `GET /scrub/{fileKey}.bif` / `.json` | 404 until the scrub engine lands |

With `GLUE_TOKEN` set, send `Authorization: Bearer <token>` or use `/k/<token>/glue.json` (a Stremio client knows an add-on only by its URL). Never expose glue to the internet.

## Environment

All optional. One `.env` file works for Docker, Compose and Unraid.

| Variable | Default | Notes |
|---|---|---|
| `GLUE_LISTEN` | `:8098` | |
| `GLUE_TOKEN` | unset | shared token; unset = open (LAN only) |
| `GLUE_DATA` | `/data` | |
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
docker run -d --name marquee-glue \
  --device /dev/dri \
  --group-add "$(stat -c %g /dev/dri/renderD128)" \
  -p 8098:8098 \
  -v /path/to/appdata/marquee-glue:/data \
  --env-file glue.env \
  ghcr.io/bchoor/marquee-glue:latest

curl http://localhost:8098/glue.json
```

The container runs as uid 99, gid 100 (not root). Reading `/dev/dri/renderD128` needs the host's render group, so pass `--group-add <gid>` as above (group 18 on Unraid per the spec, unverified here). Without it the start-up probe logs `hwaccel=none` and scrub falls back to software decode. The probe logs `hwaccel=vaapi` or `hwaccel=none` at start.

The image is amd64 only, built on Debian bookworm with `jellyfin-ffmpeg7` from Jellyfin's apt repository and the Intel iHD driver.

## Build

```sh
go build ./... && go vet ./...
docker build -t marquee-glue .
```

Licence: Apache-2.0 (`LICENSE`).
