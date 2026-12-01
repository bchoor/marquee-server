# syntax=docker/dockerfile:1
# marquee-server image: static Go binary on Debian bookworm. amd64 only in v0.1.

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
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates \
 && rm -rf /var/lib/apt/lists/*

# Non-root, uid 99 / gid 100 (Unraid nobody:users).
RUN useradd --uid 99 --gid 100 --no-create-home --shell /usr/sbin/nologin marquee \
 && install -d -o 99 -g 100 /data

COPY --from=build /out/marquee-server /usr/local/bin/marquee-server
COPY --from=ui /ui/dist /app/ui

ENV SERVER_LISTEN=:8098 SERVER_DATA=/data SERVER_UI=/app/ui
VOLUME /data
EXPOSE 8098
USER 99:100
ENTRYPOINT ["/usr/local/bin/marquee-server"]
