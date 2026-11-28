// Package meta holds the metadata routes: TMDB pass-through and OMDb scores,
// with a memory and disk cache under <data>/meta.
package meta

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type cached struct {
	Status  int       `json:"status"`
	Type    string    `json:"type"`
	Body    []byte    `json:"body"`
	Expires time.Time `json:"expires"`
}

const memMax = 4000

// cache is memory plus one JSON file per key under dir. An empty dir means
// memory only (the data dir was not writable).
type cache struct {
	dir string
	log *slog.Logger
	mu  sync.Mutex
	mem map[string]cached
}

func newCache(dataDir string, log *slog.Logger) *cache {
	c := &cache{log: log, mem: map[string]cached{}}
	dir := filepath.Join(dataDir, "meta")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Warn("meta cache dir unusable; caching in memory only", "dir", dir, "err", err)
	} else {
		c.dir = dir
	}
	return c
}

func (c *cache) file(key string) (string, string) {
	sum := sha256.Sum256([]byte(key))
	h := hex.EncodeToString(sum[:])
	return h, filepath.Join(c.dir, h[:2], h+".json")
}

// get returns the entry and whether it is still fresh. A stale entry is
// returned too, so a caller can serve it when the origin fails.
func (c *cache) get(key string) (cached, bool, bool) {
	h, p := c.file(key)
	c.mu.Lock()
	e, ok := c.mem[h]
	c.mu.Unlock()
	if !ok && c.dir != "" {
		b, err := os.ReadFile(p)
		if err != nil || json.Unmarshal(b, &e) != nil {
			return cached{}, false, false
		}
		c.put(h, e)
		ok = true
	}
	if !ok {
		return cached{}, false, false
	}
	return e, time.Now().Before(e.Expires), true
}

func (c *cache) put(h string, e cached) {
	c.mu.Lock()
	if len(c.mem) >= memMax {
		for k := range c.mem { // drop an arbitrary tenth
			delete(c.mem, k)
			if len(c.mem) < memMax*9/10 {
				break
			}
		}
	}
	c.mem[h] = e
	c.mu.Unlock()
}

func (c *cache) set(key string, e cached) {
	h, p := c.file(key)
	c.put(h, e)
	if c.dir == "" {
		return
	}
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		c.log.Warn("meta cache write failed", "err", err)
		return
	}
	_ = os.Rename(tmp, p)
}
