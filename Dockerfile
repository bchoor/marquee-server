# syntax=docker/dockerfile:1
# marquee-glue image: static Go binary on Debian bookworm with jellyfin-ffmpeg.
# amd64 only in v0.1 (Intel VAAPI).

FROM golang:1.24-bookworm AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
ARG VERSION=0.1.0
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
    -ldflags "-s -w -X github.com/bchoor/marquee-glue/internal/config.Version=${VERSION}" \
    -o /out/glue ./cmd/glue

FROM debian:bookworm-slim
# jellyfin-ffmpeg7 from Jellyfin's own apt repository (official packaging).
# It installs /usr/lib/jellyfin-ffmpeg/{ffmpeg,ffprobe,vainfo}. The Intel iHD
# VAAPI driver comes from Debian non-free; it is installed explicitly so the
# image does not depend on what the ffmpeg package recommends.
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl gnupg \
 && install -d -m 0755 /etc/apt/keyrings \
 && curl -fsSL https://repo.jellyfin.org/jellyfin_team.gpg.key | gpg --dearmor -o /etc/apt/keyrings/jellyfin.gpg \
 && printf 'Types: deb\nURIs: https://repo.jellyfin.org/debian\nSuites: bookworm\nComponents: main\nArchitectures: amd64\nSigned-By: /etc/apt/keyrings/jellyfin.gpg\n' > /etc/apt/sources.list.d/jellyfin.sources \
 && printf 'Types: deb\nURIs: http://deb.debian.org/debian\nSuites: bookworm\nComponents: non-free\nSigned-By: /usr/share/keyrings/debian-archive-keyring.gpg\n' > /etc/apt/sources.list.d/non-free.sources \
 && apt-get update \
 && apt-get install -y --no-install-recommends jellyfin-ffmpeg7 intel-media-va-driver-non-free libva-drm2 \
 && apt-get purge -y curl gnupg && apt-get autoremove -y \
 && rm -rf /var/lib/apt/lists/*

# Non-root, uid 99 / gid 100 (Unraid nobody:users). The container user needs
# read/write on /dev/dri/renderD128: pass the host's render group at run time
# with --group-add <gid> (stat -c %g /dev/dri/renderD128); see README.
RUN useradd --uid 99 --gid 100 --no-create-home --shell /usr/sbin/nologin glue \
 && install -d -o 99 -g 100 /data

COPY --from=build /out/glue /usr/local/bin/glue

ENV GLUE_LISTEN=:8098 GLUE_DATA=/data \
    FFMPEG_PATH=/usr/lib/jellyfin-ffmpeg/ffmpeg \
    LIBVA_DRIVERS_PATH=/usr/lib/jellyfin-ffmpeg/lib/dri
VOLUME /data
EXPOSE 8098
USER 99:100
ENTRYPOINT ["/usr/local/bin/glue"]
