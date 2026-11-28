// Package stremio serves the two Stremio add-on routes glue answers itself:
// the manifest and /stream/{type}/{id}.json, both backed by the media-server
// library (spec 3.4, 3.5).
package stremio

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"github.com/bchoor/marquee-glue/internal/config"
	"github.com/bchoor/marquee-glue/internal/mediaserver"
)

// Handler answers the add-on routes. Construct it only when a media server is
// configured; httpapi leaves the routes at 404 otherwise.
type Handler struct {
	Lib *mediaserver.Library
}

var idRE = regexp.MustCompile(`^tt[0-9]{1,12}(:[0-9]{1,4}:[0-9]{1,4})?$`)

func write(w http.ResponseWriter, status int, cache string, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", cache)
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false) // keep & readable in stream URLs
	_ = enc.Encode(v)
}

// Manifest serves GET /manifest.json.
func (h *Handler) Manifest(w http.ResponseWriter, _ *http.Request) {
	write(w, http.StatusOK, "public, max-age=300", map[string]any{
		"id":          "dev.marquee.glue",
		"name":        "Marquee Glue",
		"version":     config.Version,
		"description": "Your own library and helpers for Marquee",
		"resources": []any{map[string]any{
			"name": "stream", "types": []string{"movie", "series"}, "idPrefixes": []string{"tt"},
		}},
		"types":    []string{"movie", "series"},
		"catalogs": []any{},
	})
}

type streamOut struct {
	Name          string         `json:"name"`
	Title         string         `json:"title"`
	URL           string         `json:"url"`
	BehaviorHints map[string]any `json:"behaviorHints"`
	Glue          map[string]any `json:"glue"`
}

// Stream serves GET /stream/{type}/{id}.json. Nothing found, an id that is not
// an IMDb id, and a server that is down all answer 200 with an empty list; the
// last one adds X-Glue-Error so the app can say why.
func (h *Handler) Stream(w http.ResponseWriter, r *http.Request) {
	typ := r.PathValue("type")
	id, ok := strings.CutSuffix(r.PathValue("id"), ".json")
	list := []streamOut{}
	var errs []string
	if ok && (typ == "movie" || typ == "series") && idRE.MatchString(id) {
		var ss []mediaserver.Stream
		ss, errs = h.Lib.Streams(r.Context(), typ, id)
		for _, s := range ss {
			list = append(list, streamOut{
				Name: s.Name, Title: s.Title, URL: s.URL,
				BehaviorHints: map[string]any{"filename": s.Filename, "videoSize": s.Size, "notWebReady": true},
				Glue:          map[string]any{"fileKey": s.FileKey, "server": string(s.Server)},
			})
		}
	}
	if len(errs) > 0 {
		w.Header().Set("X-Glue-Error", strings.Join(errs, "; "))
	}
	cache := "public, max-age=30"
	if len(list) > 0 { // stream URLs carry the media-server key: never shared-cache them
		cache = "private, max-age=30"
	}
	if len(errs) > 0 {
		cache = "no-store"
	}
	write(w, http.StatusOK, cache, map[string]any{"streams": list})
}
