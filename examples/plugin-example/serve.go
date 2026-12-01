//go:build !wasip1

package main

import (
	"log/slog"
	"net/http"
	"os"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	addr := os.Getenv("PLUGIN_LISTEN")
	if addr == "" {
		addr = ":8099"
	}
	token := os.Getenv("MARQUEE_PLUGIN_TOKEN") // must match the host's, when set
	mux := newMux()
	handler := http.Handler(mux)
	if token != "" {
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Marquee-Plugin-Token") != token {
				write(w, 401, map[string]string{"error": "plugin token"})
				return
			}
			mux.ServeHTTP(w, r)
		})
	}
	log.Info("example plugin listening", "addr", addr)
	if err := http.ListenAndServe(addr, handler); err != nil {
		log.Error("listen", "err", err)
		os.Exit(1)
	}
}
