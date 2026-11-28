// Package tvs remembers the TVs that use the server: their name, app version,
// when each was last seen and whether it holds the live-update stream open.
// It is kept in <data>/tvs.json.
package tvs

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// VersionHeader carries the app's version ("0.1.37").
const VersionHeader = "X-Marquee-Version"

// TV is one row.
type TV struct {
	Name     string    `json:"name"`
	App      string    `json:"app,omitempty"`
	Address  string    `json:"address,omitempty"`
	LastSeen time.Time `json:"lastSeen"`
	Live     bool      `json:"live"` // holds GET /events open now
}

// Book is the list.
type Book struct {
	mu    sync.Mutex
	path  string
	tvs   map[string]*TV
	live  map[string]int
	dirty bool
}

// Open loads <dataDir>/tvs.json and saves it every 30 s when it changed.
func Open(dataDir string) *Book {
	b := &Book{path: filepath.Join(dataDir, "tvs.json"), tvs: map[string]*TV{}, live: map[string]int{}}
	if raw, err := os.ReadFile(b.path); err == nil {
		var list []*TV
		if json.Unmarshal(raw, &list) == nil {
			for _, t := range list {
				t.Live = false
				b.tvs[t.Name] = t
			}
		}
	}
	go func() {
		for range time.Tick(30 * time.Second) {
			b.save()
		}
	}()
	return b
}

// IsTV tells a TV's request from the admin page's or a browser's: the app
// names itself, or speaks through OkHttp (builds before it named itself).
func IsTV(r *http.Request, name string) bool {
	if name == "Admin page" {
		return false
	}
	return r.Header.Get("X-Marquee-Client") != "" || strings.HasPrefix(r.UserAgent(), "okhttp")
}

// Seen notes a request from the TV called name.
func (b *Book) Seen(r *http.Request, name, addr string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.tvs[name]
	if t == nil {
		if len(b.tvs) >= 50 {
			return
		}
		t = &TV{Name: name}
		b.tvs[name] = t
	}
	if v := strings.TrimSpace(r.Header.Get(VersionHeader)); v != "" && len(v) <= 20 {
		t.App = v
	}
	t.Address = addr
	// a write per request is not needed: the minute is enough
	if time.Since(t.LastSeen) > time.Minute {
		b.dirty = true
	}
	t.LastSeen = time.Now().UTC()
}

// Live marks name as holding the event stream until the returned func runs.
func (b *Book) Live(name string) func() {
	if b == nil {
		return func() {}
	}
	b.mu.Lock()
	b.live[name]++
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		b.live[name]--
		if b.live[name] <= 0 {
			delete(b.live, name)
		}
		b.mu.Unlock()
	}
}

// List is every TV, most recently seen first.
func (b *Book) List() []TV {
	out := []TV{}
	if b == nil {
		return out
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, t := range b.tvs {
		c := *t
		c.Live = b.live[t.Name] > 0
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeen.After(out[j].LastSeen) })
	return out
}

// Forget drops name; it comes back the next time that TV calls.
func (b *Book) Forget(name string) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	_, ok := b.tvs[name]
	delete(b.tvs, name)
	b.dirty = true
	b.mu.Unlock()
	b.save()
	return ok
}

func (b *Book) save() {
	b.mu.Lock()
	if !b.dirty {
		b.mu.Unlock()
		return
	}
	list := make([]*TV, 0, len(b.tvs))
	for _, t := range b.tvs {
		list = append(list, t)
	}
	b.dirty = false
	b.mu.Unlock()
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return
	}
	tmp := b.path + ".tmp"
	if os.WriteFile(tmp, raw, 0o644) == nil {
		_ = os.Rename(tmp, b.path)
	}
}
