// Command marquee-server is the HTTP server the Marquee TV app talks to.
package main

import (
	"context"
	"errors"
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
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	cfg, err := config.Load(os.Getenv)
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

	lib := mediaserver.New(cfg, log)
	tmdb := meta.NewTMDB(cfg.TMDBToken, cfg.Data, log)
	omdb := meta.NewOMDB(cfg.OMDBKey, cfg.OMDBDailyStop, cfg.Data, log)
	// Start-up probes run beside the server so a slow or dead upstream never
	// delays listening; /server.json reports each feature as it answers.
	if lib != nil {
		go lib.Probe(ctx)
	}
	if tmdb != nil {
		go tmdb.Probe(ctx)
	}

	srv := &http.Server{
		Addr: cfg.Listen,
		Handler: httpapi.New(httpapi.Options{
			Config: cfg,
			Probe:  probe,
			Log:    log,

			Library: lib,
			TMDB:    tmdb,
			OMDB:    omdb,
			// Scrub is nil until step 3 wires internal/scrub in here.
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
