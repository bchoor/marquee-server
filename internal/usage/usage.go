// Package usage counts the server's calls to third-party services (TMDB,
// OMDb, Trakt) per day, per service and per client, so the free-tier limits
// can be watched on the admin page. Counts are kept for today and yesterday
// (UTC days) and saved to <data>/usage.json.
package usage

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Kind is what happened to one request.
type Kind int

const (
	Upstream Kind = iota // the service was called and answered
	Cached               // answered from the server's cache, no call made
	Refused              // the service (or our own daily stop) said too many requests
	Failed               // the call failed (network, 5xx)
)

// Counts are one day's numbers.
type Counts struct {
	Upstream int64 `json:"upstream"`
	Cached   int64 `json:"cached"`
	Refused  int64 `json:"refused"`
	Failed   int64 `json:"failed"`
}

func (c *Counts) add(k Kind) {
	switch k {
	case Upstream:
		c.Upstream++
	case Cached:
		c.Cached++
	case Refused:
		c.Refused++
	case Failed:
		c.Failed++
	}
}

type day struct {
	Day      string                        `json:"day"`
	Services map[string]*Counts            `json:"services"`
	Clients  map[string]map[string]*Counts `json:"clients"` // service -> client -> counts
}

func newDay(d string) *day {
	return &day{Day: d, Services: map[string]*Counts{}, Clients: map[string]map[string]*Counts{}}
}

// Limit describes a service's free tier, shown next to its numbers.
type Limit struct {
	Daily int64  `json:"daily,omitempty"` // calls a day, 0 when the service has no daily cap
	Note  string `json:"note"`
}

// Meter holds the counts. A nil *Meter counts nothing.
type Meter struct {
	mu        sync.Mutex
	today     *day
	yesterday *day
	limits    map[string]Limit
	backoff   map[string]time.Time // service -> refusing until
	path      string
	dirty     bool
	log       *slog.Logger
}

var std *Meter

// Default is the meter the service clients record to (set by Open).
func Default() *Meter { return std }

// Open loads <data>/usage.json, starts saving it every 30 s, and makes the
// meter the Default.
func Open(dataDir string, limits map[string]Limit, log *slog.Logger) *Meter {
	m := &Meter{limits: limits, backoff: map[string]time.Time{}, path: filepath.Join(dataDir, "usage.json"), log: log}
	var saved struct {
		Today     *day `json:"today"`
		Yesterday *day `json:"yesterday"`
	}
	if b, err := os.ReadFile(m.path); err == nil && json.Unmarshal(b, &saved) == nil {
		m.today, m.yesterday = saved.Today, saved.Yesterday
	}
	m.roll()
	go func() {
		for range time.Tick(30 * time.Second) {
			m.save()
		}
	}()
	std = m
	return m
}

func dayOf(t time.Time) string { return t.UTC().Format("2006-01-02") }

// roll moves to a new day when the UTC date changed. Caller holds mu (or is Open).
func (m *Meter) roll() {
	d := dayOf(time.Now())
	if m.today != nil && m.today.Day == d {
		return
	}
	if m.today != nil && m.today.Day == dayOf(time.Now().Add(-24*time.Hour)) {
		m.yesterday = m.today
	} else if m.today != nil {
		m.yesterday = nil
	}
	m.today = newDay(d)
	m.dirty = true
}

// Add records one request to service, made for the client named in ctx.
func (m *Meter) Add(ctx context.Context, service string, k Kind) {
	if m == nil {
		return
	}
	client := ClientOf(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.roll()
	c := m.today.Services[service]
	if c == nil {
		c = &Counts{}
		m.today.Services[service] = c
	}
	c.add(k)
	cl := m.today.Clients[service]
	if cl == nil {
		cl = map[string]*Counts{}
		m.today.Clients[service] = cl
	}
	cc := cl[client]
	if cc == nil {
		if len(cl) >= 50 { // keep the file small if something odd names itself per request
			client = "other"
			cc = cl[client]
		}
		if cc == nil {
			cc = &Counts{}
			cl[client] = cc
		}
	}
	cc.add(k)
	m.dirty = true
}

// Backoff notes that service refuses calls until t (from its Retry-After).
func (m *Meter) Backoff(service string, until time.Time) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.backoff[service] = until
	m.mu.Unlock()
}

func (m *Meter) save() {
	m.mu.Lock()
	if !m.dirty {
		m.mu.Unlock()
		return
	}
	b, err := json.Marshal(map[string]*day{"today": m.today, "yesterday": m.yesterday})
	m.dirty = false
	m.mu.Unlock()
	if err != nil {
		return
	}
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err == nil {
		err = os.Rename(tmp, m.path)
		if err != nil {
			m.log.Warn("usage save failed", "cause", err.Error())
		}
	}
}

// ---- Report ----

type ClientRow struct {
	Name string `json:"name"`
	Counts
}

type ServiceRow struct {
	Name      string      `json:"name"`
	Limit     Limit       `json:"limit"`
	Today     Counts      `json:"today"`
	Yesterday Counts      `json:"yesterday"`
	Clients   []ClientRow `json:"clients"`                 // today, busiest first
	Until     *time.Time  `json:"refusingUntil,omitempty"` // backing off until then
}

type Report struct {
	Day      string       `json:"day"`
	Services []ServiceRow `json:"services"`
}

// Report is what GET /usage returns.
func (m *Meter) Report() Report {
	if m == nil {
		return Report{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.roll()
	names := map[string]bool{}
	for n := range m.limits {
		names[n] = true
	}
	for n := range m.today.Services {
		names[n] = true
	}
	out := Report{Day: m.today.Day}
	for n := range names {
		row := ServiceRow{Name: n, Limit: m.limits[n]}
		if c := m.today.Services[n]; c != nil {
			row.Today = *c
		}
		if m.yesterday != nil {
			if c := m.yesterday.Services[n]; c != nil {
				row.Yesterday = *c
			}
		}
		for cn, c := range m.today.Clients[n] {
			row.Clients = append(row.Clients, ClientRow{Name: cn, Counts: *c})
		}
		sort.Slice(row.Clients, func(i, j int) bool {
			a, b := row.Clients[i], row.Clients[j]
			return a.Upstream+a.Cached > b.Upstream+b.Cached
		})
		if u, ok := m.backoff[n]; ok && time.Now().Before(u) {
			u := u
			row.Until = &u
		}
		out.Services = append(out.Services, row)
	}
	sort.Slice(out.Services, func(i, j int) bool { return out.Services[i].Name < out.Services[j].Name })
	return out
}

// ---- Clients ----

type ctxKey struct{}

// Header is the request header a client names itself with.
const Header = "X-Marquee-Client"

// WithClient names the client making the request.
func WithClient(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, ctxKey{}, name)
}

// ClientOf is the client named in ctx, else "server" (the server's own work,
// such as Trakt's minute check).
func ClientOf(ctx context.Context) string {
	if s, ok := ctx.Value(ctxKey{}).(string); ok && s != "" {
		return s
	}
	return "server"
}

// Name works out a request's client: its X-Marquee-Client header, else its
// address.
func Name(r *http.Request) string {
	if s := strings.TrimSpace(r.Header.Get(Header)); s != "" {
		s = strings.Map(func(c rune) rune {
			if c < 32 || c == 127 {
				return -1
			}
			return c
		}, s)
		if len(s) > 40 {
			s = s[:40]
		}
		if s != "" {
			return s
		}
	}
	return Address(r)
}

// Address is the caller's address: the first X-Forwarded-For entry, else the
// connection's.
func Address(r *http.Request) string {
	if f := r.Header.Get("X-Forwarded-For"); f != "" { // behind Traefik
		if h := strings.TrimSpace(strings.Split(f, ",")[0]); h != "" {
			return h
		}
	}
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return h
	}
	return "unknown"
}
