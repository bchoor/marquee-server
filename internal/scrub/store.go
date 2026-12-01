package scrub

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// Engine is the picture recipe a set was made with; kept in meta.json and in the ETag.
const Engine = 1

// stDone is the state of a file that has its full set. meta.json files written before the
// server stopped making pictures can carry other states (queued, running, partial, failed,
// conflict, paused, following): those files have no full set and are not served.
const stDone = "done"

// Meta is meta.json in a file's folder.
type Meta struct {
	Key        string    `json:"key"`
	Bytes      int64     `json:"bytes"`
	DurationMs int64     `json:"durationMs"`
	IntervalMs int64     `json:"intervalMs"`
	Width      int       `json:"width"`
	Count      int       `json:"count"`
	Engine     int       `json:"engine"`
	SourceHost string    `json:"sourceHost"`           // "client" for a set a client handed in
	Name       string    `json:"name,omitempty"`       // the file's name, for the admin page (never the URL)
	Title      string    `json:"title,omitempty"`      // the movie or episode the client says this file is
	ReusedFrom string    `json:"reusedFrom,omitempty"` // pictures taken from this key (same title and length)
	State      string    `json:"state"`
	Created    time.Time `json:"created"`
	Updated    time.Time `json:"updated"`
	Finished   time.Time `json:"finished,omitempty"`
}

// store is /data/scrub/<kk>/<fileKey>/, kk = first 2 hex of sha1(fileKey).
type store struct{ root string }

func (s store) dir(key string) string {
	h := sha1.Sum([]byte(key))
	return filepath.Join(s.root, hex.EncodeToString(h[:1]), key)
}

func (s store) path(key, name string) string { return filepath.Join(s.dir(key), name) }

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
