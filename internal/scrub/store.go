package scrub

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// Engine is raised when the picture recipe changes (interval, size, colour path);
// BIFs made by an older engine are served until they are rebuilt on the next request with a url.
const Engine = 1

// Job states saved in meta.json.
const (
	stQueued   = "queued"
	stRunning  = "running"
	stPartial  = "partial"
	stDone     = "done"
	stFailed   = "failed"
	stConflict = "conflict"
	stPaused   = "paused"    // stopped by DELETE; resumes on the next GET, not on a restart
	stFollow   = "following" // same title and length as another file's unfinished job: uses that job's pictures
)

// Meta is meta.json in a file's folder.
type Meta struct {
	Key        string     `json:"key"`
	Bytes      int64      `json:"bytes"`
	DurationMs int64      `json:"durationMs"`
	IntervalMs int64      `json:"intervalMs"`
	Width      int        `json:"width"`
	Count      int        `json:"count"`
	Engine     int        `json:"engine"`
	SourceHost string     `json:"sourceHost"`
	Name       string     `json:"name,omitempty"`       // the file's name, for the admin page (never the URL)
	Passes     []PassStat `json:"passes,omitempty"`     // each pass's count and time, kept when a job stops
	Title      string     `json:"title,omitempty"`      // the movie or episode the client says this file is
	ReusedFrom string     `json:"reusedFrom,omitempty"` // pictures taken from this key (same title and length)
	URLHash    string     `json:"urlHash,omitempty"`    // sha256 of the last url, to tell a fresh link from the old one
	State      string     `json:"state"`
	Tries      int        `json:"tries"`
	Error      string     `json:"error,omitempty"`
	Created    time.Time  `json:"created"`
	Updated    time.Time  `json:"updated"`
	Finished   time.Time  `json:"finished,omitempty"`
}

// store is /data/scrub/<kk>/<fileKey>/, kk = first 2 hex of sha1(fileKey).
type store struct{ root string }

func (s store) dir(key string) string {
	h := sha1.Sum([]byte(key))
	return filepath.Join(s.root, hex.EncodeToString(h[:1]), key)
}

func (s store) path(key, name string) string { return filepath.Join(s.dir(key), name) }
func (s store) work(key string) string       { return filepath.Join(s.dir(key), "work") }

func (s store) readMeta(key string) (*Meta, error) {
	b, err := os.ReadFile(s.path(key, "meta.json"))
	if err != nil {
		return nil, err
	}
	var m Meta
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func (s store) writeMeta(m *Meta) error {
	m.Updated = time.Now().UTC()
	b, _ := json.MarshalIndent(m, "", "  ")
	return writeAtomic(s.path(m.Key, "meta.json"), b, 0o644)
}

// jobFile keeps the stream url for a restart; mode 0600, deleted when the job ends.
type jobFile struct {
	URL string `json:"url"`
}

func (s store) saveURL(key, url string) error {
	if err := os.MkdirAll(s.work(key), 0o755); err != nil {
		return err
	}
	b, _ := json.Marshal(jobFile{url})
	return writeAtomic(filepath.Join(s.work(key), "job.json"), b, 0o600)
}

func (s store) loadURL(key string) string {
	b, err := os.ReadFile(filepath.Join(s.work(key), "job.json"))
	if err != nil {
		return ""
	}
	var j jobFile
	if json.Unmarshal(b, &j) != nil {
		return ""
	}
	return j.URL
}

func urlHash(raw string) string {
	h := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(h[:])
}

func writeAtomic(path string, b []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp") // one per writer
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(f.Name(), mode)
	}
	if err != nil {
		os.Remove(f.Name())
		return err
	}
	return os.Rename(f.Name(), path)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil || !errors.Is(err, os.ErrNotExist)
}

// unfinished lists keys whose folder has a meta.json in a state other than done, failed, conflict or paused.
func (s store) unfinished() []string {
	var out []string
	metas, _ := filepath.Glob(filepath.Join(s.root, "*", "*", "meta.json"))
	for _, p := range metas {
		key := filepath.Base(filepath.Dir(p))
		m, err := s.readMeta(key)
		if err != nil {
			continue
		}
		switch m.State {
		case stDone, stFailed, stConflict, stPaused, stFollow:
		default:
			out = append(out, key)
		}
	}
	return out
}
