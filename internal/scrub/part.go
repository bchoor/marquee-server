package scrub

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"
)

// A part set is the pictures a client has made of a file so far, handed in while it is
// still making them and when the film is closed. Another play of the file, on any client,
// starts from it and makes only the spots it lacks. It is stored as part.bif beside the
// file's folder (one index entry per spot, an empty entry for a spot without a picture)
// and is never served as the full set. The full set's arrival removes it.
const (
	partFile = "part.bif"
	partMeta = "part.json"
)

// PartMeta is part.json: what the part set is of, for the title and length match.
type PartMeta struct {
	Key        string    `json:"key"`
	Title      string    `json:"title,omitempty"`
	DurationMs int64     `json:"durationMs"`
	Count      int       `json:"count"`    // spots in the index
	Pictures   int       `json:"pictures"` // spots with a picture
	Updated    time.Time `json:"updated"`
}

func (s *Service) readPart(key string) *PartMeta {
	b, err := os.ReadFile(s.st.path(key, partMeta))
	if err != nil || !exists(s.st.path(key, partFile)) {
		return nil
	}
	var m PartMeta
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return &m
}

// dropPart removes a file's part set (its full set has arrived).
func (s *Service) dropPart(key string) {
	os.Remove(s.st.path(key, partFile))
	os.Remove(s.st.path(key, partMeta))
}

// ServePartPut answers PUT /scrub/{fileKey}.part.bif: the pictures a client has made so
// far. A file that already has its full set keeps it and stores nothing. The log names
// the key and sizes only.
func (s *Service) ServePartPut(w http.ResponseWriter, r *http.Request, key string) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPutBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "over " + strconv.Itoa(maxPutBytes>>20) + " MB"}, 0)
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the upload was cut off"}, 0)
		return
	}
	count, pictures, err := checkPartBIF(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()}, 0)
		return
	}
	if m := s.has(key); m != nil {
		writeJSON(w, http.StatusOK, map[string]any{"state": stDone, "kept": true, "count": m.Count}, 0)
		return
	}
	q := r.URL.Query()
	pm := &PartMeta{Key: key, Count: count, Pictures: pictures, Updated: time.Now().UTC()}
	if t := q.Get("title"); titleRE.MatchString(t) {
		pm.Title = t
	}
	if d, _ := strconv.ParseInt(q.Get("durationMs"), 10, 64); d > 0 {
		pm.DurationMs = d
	}
	if err := writeAtomic(s.st.path(key, partFile), body, 0o644); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot write data folder"}, 0)
		return
	}
	b, _ := json.MarshalIndent(pm, "", "  ")
	if err := writeAtomic(s.st.path(key, partMeta), b, 0o644); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot write data folder"}, 0)
		return
	}
	if pm.Title != "" {
		s.addTitle(&Meta{Key: key, Title: pm.Title})
	}
	s.log.Info("scrub part handed in", "key", key, "pictures", pictures, "spots", count, "bytes", len(body))
	writeJSON(w, http.StatusOK, map[string]any{"state": "part", "pictures": pictures, "count": count}, 0)
}

// ServePart answers GET /scrub/{fileKey}.part.bif: the part set of this file, or of
// another file of the same title and length (?title=, ?durationMs=), the one with the most
// pictures; 404 when there is none. A file that has its full set has no part set.
func (s *Service) ServePart(w http.ResponseWriter, r *http.Request, key string) {
	best := s.readPart(key)
	q := r.URL.Query()
	title := q.Get("title")
	durMs, _ := strconv.ParseInt(q.Get("durationMs"), 10, 64)
	if titleRE.MatchString(title) && durMs > 0 {
		for _, k := range s.siblings(title) {
			if k == key {
				continue
			}
			pm := s.readPart(k)
			if pm == nil || s.has(k) != nil {
				continue
			}
			if d := pm.DurationMs - durMs; d > reuseTolMs || d < -reuseTolMs {
				continue
			}
			if best == nil || pm.Pictures > best.Pictures {
				best = pm
			}
		}
	}
	if best == nil || s.has(best.Key) != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no part set"}, 0)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Scrub-Pictures", strconv.Itoa(best.Pictures))
	http.ServeFile(w, r, s.st.path(best.Key, partFile))
}
