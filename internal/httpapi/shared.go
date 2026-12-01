package httpapi

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/bchoor/marquee-server/internal/shared"
)

// household serves GET /household: what every TV shares (the Trakt app's keys,
// the main user's name, the profiles); 404 until a TV sent it.
func (s *server) household(w http.ResponseWriter, _ *http.Request) {
	doc := s.Shared.Household()
	if doc == nil {
		writeJSON(w, http.StatusNotFound, "no-store", map[string]string{"error": "none yet"})
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(doc)
}

// householdPut serves PUT /household: a TV's copy, kept when it is the newer one (409 when older).
func (s *server) householdPut(w http.ResponseWriter, r *http.Request) {
	b, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil || !json.Valid(b) {
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": "bad body"})
		return
	}
	if !s.Shared.SetHousehold(b) {
		writeJSON(w, http.StatusConflict, "no-store", map[string]string{"error": "older than the server's"})
		return
	}
	s.Log.Info("household: updated") // never the document: it holds the Trakt secret
	w.WriteHeader(http.StatusNoContent)
}

// deadSources serves GET /dead-sources: sources marked DOWN (or cleared) in the last week, by key.
func (s *server) deadSources(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, "no-store", map[string]any{"marks": s.Shared.Dead()})
}

// deadSourcesAdd serves POST /dead-sources {"marks": {key: {at, dead}}}.
func (s *server) deadSourcesAdd(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Marks map[string]shared.Mark `json:"marks"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&in) != nil {
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": "bad body"})
		return
	}
	s.Shared.AddDead(in.Marks)
	w.WriteHeader(http.StatusNoContent)
}

// spots serves GET /spots?profile=: that profile's spots, newest first.
func (s *server) spots(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, "no-store", map[string]any{"spots": s.Shared.Spots(r.URL.Query().Get("profile"))})
}

// spotsSet serves POST /spots?profile=: one spot, sent every 5 s while a TV plays.
func (s *server) spotsSet(w http.ResponseWriter, r *http.Request) {
	var sp shared.Spot
	if json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&sp) != nil {
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": "bad body"})
		return
	}
	s.Shared.SetSpot(r.URL.Query().Get("profile"), sp)
	w.WriteHeader(http.StatusNoContent)
}
