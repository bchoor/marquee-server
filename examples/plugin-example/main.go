// Command plugin-example is the reference marquee-server plugin: the smallest
// working implementation of the contract in docs/plugins.md. It serves a
// catalog of public test videos (one clear, one Widevine-protected with
// Google's public test licence server) behind a fake device-code sign-in, so
// every operation can be exercised end to end without any account.
//
// Run:   go run ./examples/plugin-example            (listens on :8099)
// Wire:  MARQUEE_PLUGINS=example=http://localhost:8099 marquee-server
//
// Copy this file to start a new plugin. Keep the shapes; replace the data.
package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"html"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
)

// Item is one title, as every catalog operation returns it (docs/plugins.md).
type Item struct {
	ID          string `json:"id"`
	Type        string `json:"type"` // movie | series | episode | live
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	Year        int    `json:"year,omitempty"`
	Poster      string `json:"poster,omitempty"`   // 2:3
	Backdrop    string `json:"backdrop,omitempty"` // 16:9, no text
	Still       string `json:"still,omitempty"`    // episode frame, 16:9
	SeriesID    string `json:"series_id,omitempty"`
	Season      int    `json:"season,omitempty"`
	Episode     int    `json:"episode,omitempty"`
	DurationS   int    `json:"duration_s,omitempty"`
	AirDate     string `json:"air_date,omitempty"` // YYYY-MM-DD
	IDs         IDs    `json:"ids,omitempty"`
}

// IDs ties a title to TMDB and IMDb when the provider knows them, so the app can
// merge it with what it already shows.
type IDs struct {
	TMDB int    `json:"tmdb,omitempty"`
	IMDb string `json:"imdb,omitempty"`
}

const (
	tosPoster = "https://mango.blender.org/wp-content/uploads/2012/09/tos-poster.png"
	tosStill  = "https://mango.blender.org/wp-content/uploads/2013/05/01_thom_celia_bridge.jpg"
	bbbPoster = "https://peach.blender.org/wp-content/uploads/title_anouncement.jpg"
	bbbWide   = "https://peach.blender.org/wp-content/uploads/bbb-splash.png"
	clearMPD  = "https://storage.googleapis.com/wvmedia/clear/h264/tears/tears.mpd"
	bbbMPD    = "https://dash.akamaized.net/akamai/bbb_30fps/bbb_30fps.mpd"
	wvMPD     = "https://storage.googleapis.com/wvmedia/cenc/h264/tears/tears.mpd"
	wvProxy   = "https://proxy.uat.widevine.com/proxy?provider=widevine_test"
)

var (
	series = Item{ID: "s1", Type: "series", Title: "Test Pattern", Description: "Two episodes of the same open film: one clear, one Widevine-protected.",
		Poster: tosPoster, Backdrop: tosStill, Year: 2012}
	episodes = []Item{
		{ID: "e1", Type: "episode", SeriesID: "s1", Season: 1, Episode: 1, Title: "Clear", Description: "Tears of Steel, no DRM.", Still: tosStill, DurationS: 734, AirDate: "2012-09-26"},
		{ID: "e2", Type: "episode", SeriesID: "s1", Season: 1, Episode: 2, Title: "Widevine", Description: "Tears of Steel, Widevine-protected (test licence server).", Still: tosStill, DurationS: 734, AirDate: "2012-09-26"},
	}
	movie = Item{ID: "m1", Type: "movie", Title: "Big Buck Bunny", Year: 2008, Description: "Open movie, clear.", Poster: bbbPoster, Backdrop: bbbWide, DurationS: 596, IDs: IDs{TMDB: 10378, IMDb: "tt1254207"}}
)

type state struct {
	mu       sync.Mutex
	code     string // pending device code, "" when none
	polls    int
	signedIn bool
	settings map[string]string
}

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	addr := os.Getenv("PLUGIN_LISTEN")
	if addr == "" {
		addr = ":8099"
	}
	token := os.Getenv("MARQUEE_PLUGIN_TOKEN") // must match the host's, when set
	st := &state{settings: map[string]string{"greeting": "Hello", "show_movie": "true"}}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /manifest", func(w http.ResponseWriter, _ *http.Request) {
		write(w, 200, map[string]any{
			"id": "example", "name": "Example", "version": "1.0.0", "api": 1,
			"capabilities":  []string{"signin", "catalog", "stream", "license", "settings"},
			"signin":        []string{"device_code"},
			"settings_page": true,
		})
	})

	// Sign-in: start → show code → app polls → done. A real plugin calls its
	// provider here and stores the resulting token itself (never in the host).
	mux.HandleFunc("GET /signin", func(w http.ResponseWriter, _ *http.Request) {
		st.mu.Lock()
		defer st.mu.Unlock()
		write(w, 200, map[string]any{"signed_in": st.signedIn, "account": map[bool]string{true: "demo"}[st.signedIn]})
	})
	mux.HandleFunc("POST /signin/start", func(w http.ResponseWriter, _ *http.Request) {
		st.mu.Lock()
		defer st.mu.Unlock()
		b := make([]byte, 3)
		_, _ = rand.Read(b)
		st.code, st.polls = strings.ToUpper(hex.EncodeToString(b)), 0
		write(w, 200, map[string]any{"method": "device_code", "code": st.code, "url": "https://example.com/activate", "interval_s": 2, "expires_s": 300})
	})
	mux.HandleFunc("POST /signin/poll", func(w http.ResponseWriter, _ *http.Request) {
		st.mu.Lock()
		defer st.mu.Unlock()
		switch {
		case st.code == "":
			write(w, 200, map[string]string{"state": "expired"})
		case st.polls < 1: // the demo "activates" on the second poll
			st.polls++
			write(w, 200, map[string]string{"state": "pending"})
		default:
			st.code, st.signedIn = "", true
			write(w, 200, map[string]string{"state": "done"})
		}
	})
	mux.HandleFunc("DELETE /signin", func(w http.ResponseWriter, _ *http.Request) {
		st.mu.Lock()
		st.signedIn = false
		st.mu.Unlock()
		write(w, 200, map[string]bool{"signed_in": false})
	})

	// Catalog. The X-Marquee-Profile header names the app profile asking; a
	// plugin may answer each profile differently (a curated list, its own progress).
	mux.HandleFunc("GET /catalog/rows", func(w http.ResponseWriter, r *http.Request) {
		if !signedIn(st, w) {
			return
		}
		rows := []map[string]any{{"id": "shows", "title": st.get("greeting") + ", " + profile(r), "items": []Item{series}}}
		if st.get("show_movie") == "true" {
			rows = append(rows, map[string]any{"id": "movies", "title": "Movies", "items": []Item{movie}})
		}
		write(w, 200, map[string]any{"rows": rows})
	})
	mux.HandleFunc("GET /catalog/rows/{row}", func(w http.ResponseWriter, r *http.Request) {
		if !signedIn(st, w) {
			return
		}
		var items []Item
		switch r.PathValue("row") {
		case "shows":
			items = []Item{series}
		case "movies":
			items = []Item{movie}
		default:
			write(w, 404, map[string]string{"error": "no such row"})
			return
		}
		off, lim := page(r)
		write(w, 200, map[string]any{"items": slice(items, off, lim), "total": len(items), "offset": off})
	})
	mux.HandleFunc("GET /catalog/series/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !signedIn(st, w) {
			return
		}
		if r.PathValue("id") != series.ID {
			write(w, 404, map[string]string{"error": "no such series"})
			return
		}
		write(w, 200, map[string]any{"series": series, "seasons": []map[string]any{{"number": 1, "title": "Season 1", "episodes": len(episodes)}}})
	})
	mux.HandleFunc("GET /catalog/series/{id}/season/{n}", func(w http.ResponseWriter, r *http.Request) {
		if !signedIn(st, w) {
			return
		}
		if r.PathValue("id") != series.ID || r.PathValue("n") != "1" {
			write(w, 404, map[string]string{"error": "no such season"})
			return
		}
		off, lim := page(r)
		write(w, 200, map[string]any{"items": slice(episodes, off, lim), "total": len(episodes), "offset": off})
	})
	mux.HandleFunc("GET /catalog/item/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !signedIn(st, w) {
			return
		}
		if it, ok := find(r.PathValue("id")); ok {
			write(w, 200, it)
			return
		}
		write(w, 404, map[string]string{"error": "no such item"})
	})
	mux.HandleFunc("GET /catalog/search", func(w http.ResponseWriter, r *http.Request) {
		if !signedIn(st, w) {
			return
		}
		q := strings.ToLower(r.URL.Query().Get("q"))
		var out []Item
		for _, it := range append([]Item{series, movie}, episodes...) {
			if q != "" && strings.Contains(strings.ToLower(it.Title), q) {
				out = append(out, it)
			}
		}
		write(w, 200, map[string]any{"items": out})
	})

	// Stream: where the player fetches the manifest, and how it gets a licence.
	// license.url may point at the provider directly (as here) or back through
	// the host at /plugins/{id}/license/{item} when the provider needs a
	// wrapped request; the player always sends the raw Widevine challenge.
	mux.HandleFunc("GET /stream/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !signedIn(st, w) {
			return
		}
		switch r.PathValue("id") {
		case "e1":
			write(w, 200, map[string]any{"manifest_url": clearMPD, "manifest_type": "dash", "drm": nil})
		case "m1":
			write(w, 200, map[string]any{"manifest_url": bbbMPD, "manifest_type": "dash", "drm": nil})
		case "e2":
			write(w, 200, map[string]any{"manifest_url": wvMPD, "manifest_type": "dash",
				"drm": map[string]any{"type": "widevine", "license_url": wvProxy, "license_headers": map[string]string{}}})
		default:
			write(w, 404, map[string]string{"error": "no such item"})
		}
	})
	// License pass-through, for providers that wrap the challenge. This demo
	// does not need it, so it says so; a plugin that does would POST the
	// challenge to its provider here and return the licence bytes.
	mux.HandleFunc("POST /license/{id}", func(w http.ResponseWriter, _ *http.Request) {
		write(w, 501, map[string]string{"error": "this plugin hands the player the licence URL directly"})
	})

	// Settings: plain fields the host's admin page can draw, plus an optional
	// HTML page of the plugin's own for anything richer (a curated list).
	mux.HandleFunc("GET /settings", func(w http.ResponseWriter, _ *http.Request) {
		write(w, 200, map[string]any{"fields": []map[string]any{
			{"id": "greeting", "label": "Row title greeting", "type": "text", "value": st.get("greeting")},
			{"id": "show_movie", "label": "Show the Movies row", "type": "bool", "value": st.get("show_movie") == "true"},
		}})
	})
	mux.HandleFunc("PUT /settings", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
			write(w, 400, map[string]string{"error": "body must be a JSON object"})
			return
		}
		st.mu.Lock()
		for k, v := range in {
			if _, ok := st.settings[k]; ok {
				switch v := v.(type) {
				case string:
					st.settings[k] = v
				case bool:
					st.settings[k] = strconv.FormatBool(v)
				}
			}
		}
		st.mu.Unlock()
		write(w, 200, map[string]bool{"saved": true})
	})
	mux.HandleFunc("GET /settings/page", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<!doctype html><meta charset=utf-8><title>Example plugin</title><h1>Example plugin</h1><p>Greeting: " +
			html.EscapeString(st.get("greeting")) + "</p><p>A real plugin puts richer settings here, such as a curated list of shows.</p>"))
	})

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

func (s *state) get(k string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings[k]
}

func signedIn(st *state, w http.ResponseWriter) bool {
	st.mu.Lock()
	ok := st.signedIn
	st.mu.Unlock()
	if !ok {
		write(w, 401, map[string]string{"error": "signin required"})
	}
	return ok
}

func profile(r *http.Request) string {
	if p := r.Header.Get("X-Marquee-Profile"); p != "" {
		return p
	}
	return "default"
}

func page(r *http.Request) (int, int) {
	off, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	lim, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if off < 0 {
		off = 0
	}
	if lim <= 0 || lim > 500 {
		lim = 100
	}
	return off, lim
}

func slice(items []Item, off, lim int) []Item {
	if off >= len(items) {
		return []Item{}
	}
	return items[off:min(off+lim, len(items))]
}

func find(id string) (Item, bool) {
	for _, it := range append([]Item{series, movie}, episodes...) {
		if it.ID == id {
			return it, true
		}
	}
	return Item{}, false
}

func write(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
