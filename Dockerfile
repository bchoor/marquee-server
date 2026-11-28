# syntax=docker/dockerfile:1
# marquee-server image: static Go binary on Debian bookworm with jellyfin-ffmpeg.
# amd64 only in v0.1 (Intel VAAPI).

# Admin page: React + Lumen, built to static files the Go server serves.
FROM oven/bun:1.4.4 AS ui
WORKDIR /ui
COPY ui/package.json ui/bun.lock ./
RUN bun install --frozen-lockfile
COPY ui/ ./
RUN bunx --bun vite build

FROM golang:1.24-bookworm AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
ARG VERSION=0.1.0
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
    -ldflags "-s -w -X github.com/bchoor/marquee-server/internal/config.Version=${VERSION}" \
    -o /out/marquee-server ./cmd/marquee-server

FROM debian:bookworm-slim
# jellyfin-ffmpeg from Jellyfin's own apt repository (official packaging).
# It installs /usr/lib/jellyfin-ffmpeg/{ffmpeg,ffprobe,vainfo} and bundles the
# user-mode Intel iHD VAAPI driver in /usr/lib/jellyfin-ffmpeg/lib/dri.
ARG FFMPEG_PKG=jellyfin-ffmpeg7
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl gnupg \
 && install -d -m 0755 /etc/apt/keyrings \
 && curl -fsSL https://repo.jellyfin.org/jellyfin_team.gpg.key | gpg --dearmor -o /etc/apt/keyrings/jellyfin.gpg \
 && printf 'Types: deb\nURIs: https://repo.jellyfin.org/debian\nSuites: bookworm\nComponents: main\nArchitectures: amd64\nSigned-By: /etc/apt/keyrings/jellyfin.gpg\n' > /etc/apt/sources.list.d/jellyfin.sources \
 && apt-get update \
 && apt-get install -y --no-install-recommends "${FFMPEG_PKG}" \
 && apt-get purge -y curl gnupg && apt-get autoremove -y \
 && rm -rf /var/lib/apt/lists/*

# Non-root, uid 99 / gid 100 (Unraid nobody:users). The container user needs
# read/write on /dev/dri/renderD128: pass the host's render group at run time
# with --group-add <gid> (stat -c %g /dev/dri/renderD128); see README.
RUN useradd --uid 99 --gid 100 --no-create-home --shell /usr/sbin/nologin marquee \
 && install -d -o 99 -g 100 /data

COPY --from=build /out/marquee-server /usr/local/bin/marquee-server
COPY --from=ui /ui/dist /app/ui

ENV SERVER_LISTEN=:8098 SERVER_DATA=/data SERVER_UI=/app/ui \
    FFMPEG_PATH=/usr/lib/jellyfin-ffmpeg/ffmpeg \
    LIBVA_DRIVERS_PATH=/usr/lib/jellyfin-ffmpeg/lib/dri
VOLUME /data
EXPOSE 8098
USER 99:100
ENTRYPOINT ["/usr/local/bin/marquee-server"]
