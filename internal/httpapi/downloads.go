package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/bchoor/marquee-server/internal/usage"
)

// Grabs remembers who asked for each film's download (the TV or the admin
// page), so Downloads can show it. Kept in <data>/grabs.json.
type Grabs struct {
	mu   sync.Mutex
	path string
	by   map[int]string // Radarr movie id -> client name
}

// OpenGrabs loads <dataDir>/grabs.json.
func OpenGrabs(dataDir string) *Grabs {
	g := &Grabs{path: filepath.Join(dataDir, "grabs.json"), by: map[int]string{}}
	if b, err := os.ReadFile(g.path); err == nil {
		_ = json.Unmarshal(b, &g.by)
	}
	return g
}

func (g *Grabs) note(movieID int, who string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.by) > 500 { // old entries go; a film is in the queue for hours, not months
		g.by = map[int]string{}
	}
	g.by[movieID] = who
	if b, err := json.Marshal(g.by); err == nil {
		tmp := g.path + ".tmp"
		if os.WriteFile(tmp, b, 0o644) == nil {
			_ = os.Rename(tmp, g.path)
		}
	}
}

func (g *Grabs) who(movieID int) string {
	if g == nil {
		return ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.by[movieID]
}

// hub tells /events listeners that the Radarr queue changed. While anyone
// listens it reads the queue every 30 s and speaks only on a change; a Radarr
// webhook (POST /radarr/webhook) makes it read at once.
type hub struct {
	mu      sync.Mutex
	subs    map[chan struct{}]bool
	kick    chan struct{}
	last    uint64
	started bool
}

var downloads = &hub{subs: map[chan struct{}]bool{}, kick: make(chan struct{}, 1)}

func (h *hub) subscribe(s *server) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	h.subs[ch] = true
	if !h.started && s.Radarr.Up() {
		h.started = true
		go h.watch(s)
	}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}
}

func (h *hub) listeners() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

func (h *hub) watch(s *server) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-t.C:
		case <-h.kick:
		}
		if h.listeners() == 0 {
			continue
		}
		ctx, cancel := context.WithTimeout(usage.WithClient(context.Background(), "server"), 15*time.Second)
		q, err := s.Radarr.Queue(ctx)
		cancel()
		if err != nil {
			continue
		}
		f := fnv.New64a()
		for _, it := range q {
			fmt.Fprintf(f, "%d|%d|%s|%s;", it.ID, it.Pct, it.State, it.TimeLeft)
		}
		sum := f.Sum64()
		h.mu.Lock()
		changed := sum != h.last
		h.last = sum
		if changed {
			for ch := range h.subs {
				select {
				case ch <- struct{}{}:
				default:
				}
			}
		}
		h.mu.Unlock()
	}
}

// radarrWebhook: POST /radarr/webhook, for Radarr's Connect, Webhook (On
// Grab, On Import, On Download Failure). The body is not needed: any call
// makes the server read the queue now.
func (s *server) radarrWebhook(w http.ResponseWriter, _ *http.Request) {
	select {
	case downloads.kick <- struct{}{}:
	default:
	}
	w.WriteHeader(http.StatusNoContent)
}
