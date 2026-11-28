package httpapi

import (
	"net/http"
	"time"
)

// events is a server-sent event stream, so a TV hears about changes instead
// of polling. Each event is a name with an empty JSON body; the TV reloads
// what it names:
//
//	event: trakt.rows   the curated Trakt rows changed (GET /trakt/rows)
//
// A comment line every 25 s keeps proxies from closing an idle stream.
func (s *server) events(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(": hello\n\n"))
	fl.Flush()

	var trakt <-chan struct{}
	if s.Trakt != nil {
		ch, stop := s.Trakt.Subscribe()
		defer stop()
		trakt = ch
	}
	beat := time.NewTicker(25 * time.Second)
	defer beat.Stop()
	for {
		var msg string
		select {
		case <-r.Context().Done():
			return
		case <-beat.C:
			msg = ": ping\n\n"
		case <-trakt:
			msg = "event: trakt.rows\ndata: {}\n\n"
		}
		if _, err := w.Write([]byte(msg)); err != nil {
			return
		}
		fl.Flush()
	}
}
