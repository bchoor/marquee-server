// Command marquee-server is the HTTP server the Marquee TV app talks to.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/bchoor/marquee-server/internal/config"
	"github.com/bchoor/marquee-server/internal/httpapi"
	"github.com/bchoor/marquee-server/internal/mediaserver"
	"github.com/bchoor/marquee-server/internal/meta"
	"github.com/bchoor/marquee-server/internal/plugins"
	"github.com/bchoor/marquee-server/internal/radarr"
	"github.com/bchoor/marquee-server/internal/scrub"
	"github.com/bchoor/marquee-server/internal/settings"
	"github.com/bchoor/marquee-server/internal/shared"
	"github.com/bchoor/marquee-server/internal/trakt"
	"github.com/bchoor/marquee-server/internal/tvs"
	"github.com/bchoor/marquee-server/internal/usage"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	dataDir := os.Getenv("SERVER_DATA")
	if dataDir == "" {
		dataDir = "/data"
	}
	st := settings.Open(dataDir, os.Getenv) // values set on the admin page win over the environment
	cfg, err := config.Load(st.Getenv)
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(2)
	}
	if cfg.Token == "" {
		log.Warn("SERVER_TOKEN unset: API is open; keep the server on the LAN only")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	probe := config.RunProbes(ctx, cfg, log)

	usage.Open(cfg.Data, map[string]usage.Limit{
		"TMDB":    {Note: "No daily cap. TMDB refuses bursts (429); the server then waits out Retry-After and serves its cache."},
		"MDBList": {Daily: 1000, Note: fmt.Sprintf("Free key: 1,000 a day (and 1,000 per 5 minutes). The server stops itself at %d.", cfg.MDBListDailyStop)},
		"Trakt":   {Note: "Refuses bursts (429); the server then waits out Retry-After. It checks for changes once a minute."},
	}, log)
	lib := mediaserver.New(cfg, log)
	tmdb := meta.NewTMDB(cfg.TMDBToken, cfg.Data, log)
	tr := trakt.New(cfg.TraktClientID, cfg.TraktClientSecret, cfg.Data, config.Version, log)
	ratings := meta.NewRatings(cfg.MDBListKey, cfg.MDBListDailyStop, cfg.Data, log)
	// Start-up probes run beside the server so a slow or dead upstream never
	// delays listening; /server.json reports each feature as it answers.
	if lib != nil {
		go lib.Probe(ctx)
	}
	if tmdb != nil {
		go tmdb.Probe(ctx)
	}
	if tr != nil {
		go tr.Probe(ctx)
		go tr.Watch(ctx)
		go tr.Playing(ctx)
	}

	pluginList, err := plugins.Parse(cfg.Plugins)
	if err != nil {
		log.Error("MARQUEE_PLUGINS", "err", err) // the good entries still load
	}
	ext := plugins.New(ctx, plugins.Options{List: pluginList, Token: cfg.PluginToken, FetchToken: cfg.PluginFetchToken, Data: cfg.Data, Log: log})
	go ext.Watch(ctx)

	var scrubber httpapi.Scrubber
	if cfg.ScrubEnabled && probe.FFmpeg != "" {
		s, err := scrub.New(ctx, cfg, probe, lib, log)
		if err != nil {
			log.Error("scrub disabled", "err", err)
		} else {
			scrubber = s
		}
	}

	srv := &http.Server{
		Addr: cfg.Listen,
		Handler: httpapi.New(httpapi.Options{
			Config: cfg,
			Probe:  probe,
			Log:    log,

			Library: lib,
			TMDB:    tmdb,
			Ratings: ratings,
			Trakt:   tr,

			TraktProfiles: trakt.NewProfiles(ctx, cfg.TraktClientID, cfg.TraktClientSecret, cfg.Data, config.Version, log),
			Radarr:        radarr.New(cfg.RadarrURL, cfg.RadarrKey, log),
			Scrub:         scrubber,

			Settings: st,
			TVs:      tvs.Open(cfg.Data),
			Grabs:    httpapi.OpenGrabs(cfg.Data),
			Plugins:  ext,
			Shared:   shared.Open(cfg.Data),
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errc := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", cfg.Listen, "version", config.Version)
		errc <- srv.ListenAndServe()
	}()

	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Error("server", "err", err)
			os.Exit(1)
		}
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}
}
