package scrub

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/bchoor/marquee-server/internal/config"
	"github.com/bchoor/marquee-server/internal/httpapi"
	"github.com/bchoor/marquee-server/internal/mediaserver"
)

// libraryWidth is the picture width asked of a media server for its own pictures.
const libraryWidth = 320

// Service keeps the sets clients hand in and serves them.
type Service struct {
	log     *slog.Logger
	st      store
	lib     *mediaserver.Library // nil without a media server
	titleMu sync.Mutex
}

// New opens the store under <data>/scrub. lib may be nil; when set, a library file's
// (jf-/em- key) pictures come from the media server, which makes its own.
func New(cfg config.Config, lib *mediaserver.Library, log *slog.Logger) (*Service, error) {
	root := filepath.Join(cfg.Data, "scrub")
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	s := &Service{log: log, st: store{root}, lib: lib}
	// What an older server left of the sets it was still making: its work folders held the
	// link to the file. Nothing uses them now.
	for _, pat := range []string{"work", "partial.bif"} {
		old, _ := filepath.Glob(filepath.Join(root, "*", "*", pat))
		for _, p := range old {
			os.RemoveAll(p)
		}
	}
	for _, m := range s.sets() { // sets kept before titles were listed
		if m.DurationMs > 0 && m.ReusedFrom == "" {
			s.addTitle(m)
		}
	}
	return s, nil
}

// sets reads every file that has its full set.
func (s *Service) sets() []*Meta {
	var out []*Meta
	metas, _ := filepath.Glob(filepath.Join(s.st.root, "*", "*", "meta.json"))
	for _, p := range metas {
		key := filepath.Base(filepath.Dir(p))
		if m, err := s.st.readMeta(key); err == nil && m.State == stDone && exists(s.st.path(key, "index.bif")) {
			out = append(out, m)
		}
	}
	return out
}

func writeJSON(w http.ResponseWriter, code int, v any, retryAfter int) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	}
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func isLibrary(key string) bool {
	return strings.HasPrefix(key, "jf-") || strings.HasPrefix(key, "em-")
}

// has reports a file's meta when it has its full set.
func (s *Service) has(key string) *Meta {
	m, err := s.st.readMeta(key)
	if err != nil || m.State != stDone || !exists(s.st.path(key, "index.bif")) {
		return nil
	}
	return m
}

// ServeBIF answers GET /scrub/{fileKey}.bif: the stored set for this file, the set of
// another file of the same title and length (?title=, ?durationMs=), or 404.
// Nothing is ever made here and no link is read: ?url= and ?make= are ignored.
func (s *Service) ServeBIF(w http.ResponseWriter, r *http.Request, key string) {
	q := r.URL.Query()
	m := s.has(key)

	// A library video: the media server's own pictures (Jellyfin trickplay, Emby BIF).
	if m == nil && s.lib != nil && isLibrary(key) {
		b, err := s.lib.BIF(r.Context(), key, libraryWidth)
		if err == nil {
			w.Header().Set("Cache-Control", "public, max-age=86400")
			w.Header().Set("X-Scrub-Final", "1")
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(b)))
			w.Write(b)
			return
		}
		if !errors.Is(err, mediaserver.ErrNoPictures) {
			s.log.Info("scrub library pictures unavailable", "key", key)
		}
	}

	if m == nil {
		title := q.Get("title")
		durMs, _ := strconv.ParseInt(q.Get("durationMs"), 10, 64)
		if titleRE.MatchString(title) && durMs > 0 && s.reuseNow(key, title, durMs) {
			m = s.has(key)
		}
	}
	if m == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no pictures yet"}, 0)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("ETag", fmt.Sprintf(`"%s-e%d"`, key, m.Engine))
	w.Header().Set("X-Scrub-Final", "1")
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeFile(w, r, s.st.path(key, "index.bif"))
}

// ServeStatus answers GET /scrub/{fileKey}.json: whether the file has a stored set.
func (s *Service) ServeStatus(w http.ResponseWriter, _ *http.Request, key string) {
	m := s.has(key)
	if m == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no pictures yet"}, 0)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"state": stDone, "count": m.Count, "engine": m.Engine}, 0)
}

// ServeCancel answers DELETE /scrub/{fileKey}. Older clients send it when playback ends;
// there is nothing to stop, so it only says so.
func (s *Service) ServeCancel(w http.ResponseWriter, _ *http.Request, _ string) {
	writeJSON(w, http.StatusOK, map[string]string{"state": "none"}, 0)
}

// Sets lists every stored set for the admin page, the newest first. A file that uses
// another file's set (same title, same length) is that one's row, not a second one.
func (s *Service) Sets() httpapi.ScrubReport {
	rep := httpapi.ScrubReport{Sets: []httpapi.ScrubSet{}}
	all := s.sets()
	have := map[string]bool{}
	for _, m := range all {
		have[m.Key] = true
	}
	for _, m := range all {
		size := dirSize(s.st.dir(m.Key))
		rep.Bytes += size
		if m.ReusedFrom != "" && have[m.ReusedFrom] {
			continue
		}
		rep.Sets = append(rep.Sets, httpapi.ScrubSet{
			Key:       m.Key,
			Title:     m.Title,
			Name:      m.Name,
			From:      m.SourceHost,
			Count:     m.Count,
			IntervalS: int(m.IntervalMs / 1000),
			Width:     m.Width,
			DurationS: int(m.DurationMs / 1000),
			Bytes:     size,
			Stored:    m.Finished,
		})
	}
	rep.Count = len(rep.Sets)
	sort.SliceStable(rep.Sets, func(a, b int) bool { return rep.Sets[a].Stored.After(rep.Sets[b].Stored) })
	return rep
}

// Clear removes every file's folder, and the list of titles. It reports how many it removed.
func (s *Service) Clear() int {
	n := 0
	dirs, _ := filepath.Glob(filepath.Join(s.st.root, "*", "*"))
	for _, d := range dirs {
		if filepath.Base(filepath.Dir(d)) == "titles" {
			continue
		}
		if os.RemoveAll(d) == nil {
			n++
		}
	}
	os.RemoveAll(filepath.Join(s.st.root, "titles"))
	s.log.Info("scrub sets cleared", "files", n)
	return n
}

func dirSize(dir string) int64 {
	var n int64
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if i, err := d.Info(); err == nil {
				n += i.Size()
			}
		}
		return nil
	})
	return n
}
