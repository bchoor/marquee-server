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

const (
	memMax      = 4000
	memMaxBytes = 64 << 20 // total body bytes held in memory
)

// cache is memory plus one JSON file per key under dir. An empty dir means
// memory only (the data dir was not writable).
type cache struct {
	dir string
	log *slog.Logger
	mu  sync.Mutex
	mem map[string]cached
	sz  int // sum of body lengths in mem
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
	defer c.mu.Unlock()
	if old, ok := c.mem[h]; ok {
		c.sz -= len(old.Body)
		delete(c.mem, h)
	}
	if len(e.Body) > memMaxBytes/4 { // too big to hold in memory; disk still has it
		return
	}
	if len(c.mem) >= memMax || c.sz+len(e.Body) > memMaxBytes {
		// drop arbitrary entries until under 90% of both caps
		for k, v := range c.mem {
			delete(c.mem, k)
			c.sz -= len(v.Body)
			if len(c.mem) < memMax*9/10 && c.sz+len(e.Body) <= memMaxBytes*9/10 {
				break
			}
		}
	}
	c.mem[h] = e
	c.sz += len(e.Body)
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
	f, err := os.CreateTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		c.log.Warn("meta cache write failed", "err", err)
		return
	}
	tmp := f.Name()
	_, werr := f.Write(b)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		c.log.Warn("meta cache write failed", "err", werr)
		_ = os.Remove(tmp)
		return
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
	}
}
