package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/bchoor/marquee-server/internal/radarr"
	"github.com/bchoor/marquee-server/internal/usage"
)

// radarrReleases: GET /radarr/releases?tmdb=<id>. Adds the film to Radarr
// unmonitored (no search, nothing downloads) when it is not there yet, then
// lists its releases from every indexer, ranked, the best one marked.
func (s *server) radarrReleases(w http.ResponseWriter, r *http.Request) {
	if !s.Radarr.Up() {
		s.notConfigured(w, "radarr")
		return
	}
	tmdb, err := strconv.Atoi(r.URL.Query().Get("tmdb"))
	if err != nil || tmdb <= 0 {
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": "tmdb id required"})
		return
	}
	m, err := s.Radarr.Ensure(r.Context(), tmdb)
	if err != nil {
		s.radarrErr(w, err)
		return
	}
	rels, err := s.Radarr.Releases(r.Context(), m.ID)
	if err != nil {
		s.radarrErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, "no-store", map[string]any{"movieId": m.ID, "hasFile": m.HasFile, "releases": rels})
}

// radarrGrab: POST /radarr/grab {movieId, guid, indexerId}.
func (s *server) radarrGrab(w http.ResponseWriter, r *http.Request) {
	if !s.Radarr.Up() {
		s.notConfigured(w, "radarr")
		return
	}
	var b struct {
		MovieID   int    `json:"movieId"`
		GUID      string `json:"guid"`
		IndexerID int    `json:"indexerId"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&b); err != nil || b.MovieID <= 0 {
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": "movieId, guid and indexerId required"})
		return
	}
	if err := s.Radarr.Grab(r.Context(), b.MovieID, b.GUID, b.IndexerID); err != nil {
		s.radarrErr(w, err)
		return
	}
	s.Grabs.note(b.MovieID, usage.ClientOf(r.Context()))
	select {
	case downloads.kick <- struct{}{}:
	default:
	}
	s.Log.Info("radarr grab", "movieId", b.MovieID, "indexerId", b.IndexerID)
	writeJSON(w, http.StatusOK, "no-store", map[string]bool{"ok": true})
}

// radarrQueue: GET /radarr/queue.
func (s *server) radarrQueue(w http.ResponseWriter, r *http.Request) {
	if !s.Radarr.Up() {
		s.notConfigured(w, "radarr")
		return
	}
	q, err := s.Radarr.Queue(r.Context())
	if err != nil {
		s.radarrErr(w, err)
		return
	}
	for i := range q {
		q[i].AskedBy = s.Grabs.who(q[i].MovieID)
	}
	writeJSON(w, http.StatusOK, "no-store", map[string]any{"queue": q})
}

func (s *server) radarrErr(w http.ResponseWriter, err error) {
	var re *radarr.Error
	if errors.As(err, &re) {
		writeJSON(w, re.Status, "no-store", map[string]string{"error": re.Msg})
		return
	}
	s.Log.Warn("radarr", "err", err)
	writeJSON(w, http.StatusBadGateway, "no-store", map[string]string{"error": "Radarr failed"})
}
