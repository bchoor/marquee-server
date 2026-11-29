package scrub

import (
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// Files of the same title (movie, or episode) whose lengths are within reuseTolMs share
// one set of pictures: a second release of a film gets no job of its own. Releases of one
// film differ by a logo or a few seconds of credits; 10 s is one picture at the 10 s interval.
const reuseTolMs = 10000

// titleRE is what ?title= may be: an IMDb or TMDB id, with season and episode for a series
// (tt0903747:1:2). It is used as a file name, so it starts with a letter or digit.
var titleRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)

func (s *Service) titlePath(title string) string {
	return filepath.Join(s.st.root, "titles", title+".json")
}

func (s *Service) siblings(title string) []string {
	b, err := os.ReadFile(s.titlePath(title))
	if err != nil {
		return nil
	}
	var keys []string
	json.Unmarshal(b, &keys)
	return keys
}

// addTitle lists a finished file under its title.
func (s *Service) addTitle(m *Meta) {
	if m.Title == "" {
		return
	}
	s.titleMu.Lock()
	defer s.titleMu.Unlock()
	keys := s.siblings(m.Title)
	for _, k := range keys {
		if k == m.Key {
			return
		}
	}
	b, _ := json.Marshal(append(keys, m.Key))
	writeAtomic(s.titlePath(m.Title), b, 0o644)
}

// match finds a finished file of the same title and length made with the current recipe.
func (s *Service) match(title string, durMs int64, self string) *Meta {
	if title == "" || durMs <= 0 {
		return nil
	}
	for _, k := range s.siblings(title) {
		if k == self {
			continue
		}
		sm, err := s.st.readMeta(k)
		// only files with pictures of their own, so lengths cannot drift along a chain of reuses
		if err != nil || sm.State != stDone || sm.ReusedFrom != "" || sm.Engine != Engine || sm.Width != s.width ||
			sm.IntervalMs != int64(s.interval)*1000 || !exists(s.st.path(k, "index.bif")) {
			continue
		}
		if d := sm.DurationMs - durMs; d <= reuseTolMs && d >= -reuseTolMs {
			return sm
		}
	}
	return nil
}

// leaderFor finds an unfinished job of the same title and length that this file can follow
// instead of starting its own. Only an older job (or, made at the same moment, one with a
// smaller key) is followed, so two files never wait on each other.
func (s *Service) leaderFor(title string, durMs int64, self string, selfCreated time.Time) *Meta {
	if title == "" || durMs <= 0 {
		return nil
	}
	for _, k := range s.siblings(title) {
		if k == self {
			continue
		}
		sm, err := s.st.readMeta(k)
		if err != nil || sm.ReusedFrom != "" || sm.DurationMs <= 0 {
			continue
		}
		switch sm.State {
		case stQueued, stRunning, stPartial, stPaused:
		default:
			continue
		}
		if s.running(k) == nil && s.st.loadURL(k) == "" {
			continue // cannot be resumed
		}
		if !selfCreated.IsZero() && (sm.Created.After(selfCreated) || (sm.Created.Equal(selfCreated) && k > self)) {
			continue
		}
		if d := sm.DurationMs - durMs; d <= reuseTolMs && d >= -reuseTolMs {
			return sm
		}
	}
	return nil
}

// reuse gives m the pictures of a matching file, if there is one.
func (s *Service) reuse(m *Meta) bool {
	sm := s.match(m.Title, m.DurationMs, m.Key)
	if sm == nil {
		return false
	}
	if err := linkOrCopy(s.st.path(sm.Key, "index.bif"), s.st.path(m.Key, "index.bif")); err != nil {
		s.log.Warn("scrub reuse failed", "key", m.Key, "from", sm.Key, "err", err)
		return false
	}
	m.Count, m.ReusedFrom = sm.Count, sm.Key
	m.Engine, m.Width, m.IntervalMs = sm.Engine, sm.Width, sm.IntervalMs
	s.log.Info("scrub reused", "key", m.Key, "from", sm.Key, "title", m.Title)
	return true
}

// reuseNow handles a request that names the title and the length: a match is made done
// at once, before any job or fetch. It reports whether key now has its pictures.
func (s *Service) reuseNow(key, title string, durMs int64) bool {
	if s.match(title, durMs, key) == nil {
		return false
	}
	now := time.Now().UTC()
	m := &Meta{Key: key, Title: title, DurationMs: durMs, Created: now}
	if !s.reuse(m) {
		return false
	}
	m.State, m.Finished = stDone, now
	if s.st.writeMeta(m) != nil {
		return false
	}
	s.addTitle(m)
	return true
}

func durationMs(ix *Index) int64 {
	d := ix.DurationS
	if math.IsNaN(d) || math.IsInf(d, 0) || d <= 0 || d > maxSpanS {
		d = ix.Cues[len(ix.Cues)-1].Sec
	}
	return int64(d * 1000)
}

func linkOrCopy(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	os.Remove(dst)
	if os.Link(src, dst) == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(dst), filepath.Base(dst)+".*.part")
	if err != nil {
		return err
	}
	tmp := out.Name()
	defer os.Remove(tmp) // no-op after the rename
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}
