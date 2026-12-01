package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/bchoor/marquee-server/internal/trakt"
)

// The /trakt routes serve the server's one Trakt account. The app never
// talks to Trakt itself: it shows the sign-in code, pulls the curated rows and
// reports watchlist and watched changes here.

func (s *server) traktStatus(w http.ResponseWriter, r *http.Request) {
	t := s.traktFor(r)
	if t == nil {
		s.notConfigured(w, "trakt")
		return
	}
	writeJSON(w, http.StatusOK, "no-store", t.Status())
}

// traktSignIn starts a device-code sign-in. The TV shows userCode and
// verificationUrl, then polls GET /trakt/status until signedIn is true.
func (s *server) traktSignIn(w http.ResponseWriter, r *http.Request) {
	t := s.traktFor(r)
	if t == nil {
		s.notConfigured(w, "trakt")
		return
	}
	p, err := t.StartSignIn(r.Context())
	if err != nil {
		s.Log.Warn("trakt sign-in start failed", "err", err)
		writeJSON(w, http.StatusBadGateway, "no-store", map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, "no-store", p)
}

func (s *server) traktSignOut(w http.ResponseWriter, r *http.Request) {
	t := s.traktFor(r)
	if t == nil {
		s.notConfigured(w, "trakt")
		return
	}
	t.SignOut(r.Context())
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) traktRows(w http.ResponseWriter, r *http.Request) {
	t := s.traktFor(r)
	if t == nil {
		writeJSON(w, http.StatusOK, "no-store", map[string]any{"rows": []trakt.Row{}})
		return
	}
	writeJSON(w, http.StatusOK, "no-store", map[string]any{"rows": t.Rows(r.Context())})
}

func (s *server) traktWatchlist(w http.ResponseWriter, r *http.Request) {
	s.traktMark(w, r, (*trakt.Trakt).SetWatchlist)
}

func (s *server) traktWatched(w http.ResponseWriter, r *http.Request) {
	s.traktMark(w, r, (*trakt.Trakt).Watched)
}

// traktProgress is the shared watch state: paused spots and everything watched.
func (s *server) traktProgress(w http.ResponseWriter, r *http.Request) {
	t := s.traktFor(r)
	if t == nil {
		writeJSON(w, http.StatusOK, "no-store", trakt.Progress{Playback: []trakt.Spot{}, Watched: []string{}, Spots: []trakt.CutSpot{}})
		return
	}
	p := trakt.Progress{Playback: []trakt.Spot{}, Watched: []string{}}
	if t.SignedIn() {
		p = t.Progress(r.Context())
	}
	p.Spots = t.CutSpots()
	writeJSON(w, http.StatusOK, "no-store", p)
}

// traktRatings lists thumbs: {"ratings": {"tt0111161": "up"}}.
func (s *server) traktRatings(w http.ResponseWriter, r *http.Request) {
	t := s.traktFor(r)
	if t == nil || !t.SignedIn() {
		writeJSON(w, http.StatusOK, "no-store", map[string]any{"ratings": map[string]string{}})
		return
	}
	writeJSON(w, http.StatusOK, "no-store", map[string]any{"ratings": t.Ratings(r.Context())})
}

// traktRate sets or clears one thumb: {"id": "tt…", "type": "movie", "thumb": "up"}.
func (s *server) traktRate(w http.ResponseWriter, r *http.Request) {
	s.traktMark(w, r, (*trakt.Trakt).Rate)
}

func (s *server) traktPause(w http.ResponseWriter, r *http.Request) {
	s.traktMark(w, r, (*trakt.Trakt).Pause)
}

// traktPlaying takes a TV's playback report (every 10 s while playing, and on a pause or a stop);
// the server sends the spot to Trakt itself, also when the TV goes quiet.
func (s *server) traktPlaying(w http.ResponseWriter, r *http.Request) {
	t := s.traktFor(r)
	if t == nil {
		s.notConfigured(w, "trakt")
		return
	}
	var rep struct {
		trakt.Mark
		State      string `json:"state"`
		Cut        string `json:"cut"`
		Ms         int64  `json:"ms"`
		DurationMs int64  `json:"durationMs"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&rep); err != nil {
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": "bad body"})
		return
	}
	if err := t.Report(rep.Mark, rep.State, rep.Cut, rep.Ms, rep.DurationMs); err != nil {
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": "bad body"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) traktMark(w http.ResponseWriter, r *http.Request, do func(*trakt.Trakt, context.Context, trakt.Mark) (int, error)) {
	t := s.traktFor(r)
	if t == nil || !t.SignedIn() {
		s.notConfigured(w, "trakt sign-in")
		return
	}
	var m trakt.Mark
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&m); err != nil {
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": "bad body"})
		return
	}
	code, err := do(t, r.Context(), m)
	switch {
	case errors.Is(err, trakt.ErrBad):
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": "bad body"})
	case err != nil || code >= 300:
		s.Log.Warn("trakt sync failed", "status", code, "err", err)
		writeJSON(w, http.StatusBadGateway, "no-store", map[string]any{"error": "trakt", "status": code})
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// traktFor is the Trakt account of the profile asking: the X-Marquee-Profile
// header names it, and no header (or "main") is the main account. Each other
// profile has its own sign-in, rows and progress (trakt.Profiles).
func (s *server) traktFor(r *http.Request) *trakt.Trakt {
	name := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Marquee-Profile")))
	if name == "" || name == "main" || s.TraktProfiles == nil {
		return s.Trakt
	}
	return s.TraktProfiles.Get(name)
}
