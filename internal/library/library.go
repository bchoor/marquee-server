// Package library serves the Marquee-native library routes backed by the
// media-server library: GET /library/movie/{imdb} and
// GET /library/series/{imdb}/{season}/{episode}.
package library

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/bchoor/marquee-server/internal/mediaserver"
)

// Handler answers the library routes. Construct it only when a media server is
// configured; httpapi leaves the routes at 404 otherwise.
type Handler struct {
	Lib *mediaserver.Library
}

var (
	imdbRE = regexp.MustCompile(`^tt[0-9]{1,12}$`)
	numRE  = regexp.MustCompile(`^[0-9]{1,4}$`)
)

type source struct {
	Server     string `json:"server"`
	FileKey    string `json:"fileKey"`
	Title      string `json:"title"`
	URL        string `json:"url"`
	Size       int64  `json:"size"`
	Resolution string `json:"resolution"`
	HDR        string `json:"hdr"`
	Audio      string `json:"audio"`
}

func write(w http.ResponseWriter, cache string, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", cache)
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false) // keep & readable in URLs
	_ = enc.Encode(v)
}

// Movie serves GET /library/movie/{imdb}.
func (h *Handler) Movie(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("imdb")
	if !imdbRE.MatchString(id) {
		h.respond(w, r, "", "", nil, false)
		return
	}
	h.respond(w, r, "movie", id, nil, true)
}

// Episode serves GET /library/series/{imdb}/{season}/{episode}.
func (h *Handler) Episode(w http.ResponseWriter, r *http.Request) {
	id, sn, ep := r.PathValue("imdb"), r.PathValue("season"), r.PathValue("episode")
	if !imdbRE.MatchString(id) || !numRE.MatchString(sn) || !numRE.MatchString(ep) {
		h.respond(w, r, "", "", nil, false)
		return
	}
	s, _ := strconv.Atoi(sn)
	e, _ := strconv.Atoi(ep)
	h.respond(w, r, "series", id+":"+strconv.Itoa(s)+":"+strconv.Itoa(e), nil, true)
}

// respond answers 200 with a source list. Nothing found, a bad id and a server
// that is down all give an empty list; the last adds X-Server-Error so the app
// can say why.
func (h *Handler) respond(w http.ResponseWriter, r *http.Request, typ, id string, _ []string, valid bool) {
	list := []source{}
	var errs []string
	if valid {
		var ss []mediaserver.Stream
		ss, errs = h.Lib.Streams(r.Context(), typ, id)
		for _, s := range ss {
			list = append(list, source{
				Server: string(s.Server), FileKey: s.FileKey, Title: s.Title, URL: s.URL,
				Size: s.Size, Resolution: s.Resolution, HDR: s.HDR, Audio: s.Audio,
			})
		}
	}
	if len(errs) > 0 {
		w.Header().Set("X-Server-Error", strings.Join(errs, "; "))
	}
	write(w, "private", map[string]any{"sources": list})
}
