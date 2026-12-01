// Package plugins is the extension host: it calls plugins that run as their
// own HTTP services and passes the app's requests through to them.
//
// A plugin is a separate process (any language) that answers the contract in
// docs/plugins.md. The host knows each plugin only by its id and base URL
// (MARQUEE_PLUGINS="id=http://host:port,..."), reads its manifest, and
// forwards /plugins/{id}/{op}/... to it. Keeping plugins out of process means
// no provider code is built into this binary, and a plugin can be written in
// whatever its provider needs (a Kodi bridge runs Python).
package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// API is the contract version this host speaks; a plugin whose manifest
// declares another major version is listed but not served.
const API = 1

// Ops are the operations a plugin may answer. Anything else under
// /plugins/{id}/ is refused by the host before it reaches the plugin.
var Ops = []string{"manifest", "signin", "catalog", "stream", "license", "settings"}

var idRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// Manifest is what a plugin says about itself at GET /manifest.
type Manifest struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Version      string   `json:"version"`
	API          int      `json:"api"`
	Capabilities []string `json:"capabilities"`
	SignIn       []string `json:"signin,omitempty"` // device_code, password
	Live         bool     `json:"live,omitempty"`
	SettingsPage bool     `json:"settings_page,omitempty"`
}

// Status is one plugin as GET /plugins lists it.
type Status struct {
	ID       string    `json:"id"`
	Up       bool      `json:"up"`
	Error    string    `json:"error,omitempty"`
	Manifest *Manifest `json:"manifest,omitempty"`
	Checked  time.Time `json:"checked"`
}

type plugin struct {
	id    string
	base  *url.URL
	proxy *httputil.ReverseProxy

	mu sync.Mutex
	st Status
}

// Host holds the configured plugins.
type Host struct {
	log     *slog.Logger
	token   string // sent to every plugin as X-Marquee-Plugin-Token
	client  *http.Client
	plugins map[string]*plugin
}

// Parse reads "id=url,id=url". An empty string means no plugins.
func Parse(s string) (map[string]*url.URL, error) {
	out := map[string]*url.URL{}
	var errs []string
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, raw, ok := strings.Cut(part, "=")
		id = strings.TrimSpace(id)
		u, err := url.Parse(strings.TrimRight(strings.TrimSpace(raw), "/"))
		switch {
		case !ok || !idRE.MatchString(id):
			errs = append(errs, fmt.Sprintf("%q: id must be lower-case letters, digits and dashes", id))
		case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "":
			errs = append(errs, fmt.Sprintf("%s: not an http(s) URL", id))
		case out[id] != nil:
			errs = append(errs, fmt.Sprintf("%s: listed twice", id))
		default:
			out[id] = u
		}
	}
	if len(errs) > 0 {
		return out, errors.New(strings.Join(errs, "; "))
	}
	return out, nil
}

// New returns a host for the parsed plugins, or nil when there are none, so
// every route answers as if the feature did not exist.
func New(list map[string]*url.URL, token string, log *slog.Logger) *Host {
	if len(list) == 0 {
		return nil
	}
	h := &Host{log: log, token: token, client: &http.Client{Timeout: 10 * time.Second}, plugins: map[string]*plugin{}}
	for id, base := range list {
		p := &plugin{id: id, base: base, st: Status{ID: id}}
		p.proxy = h.newProxy(p)
		h.plugins[id] = p
	}
	return h
}

// Watch reads every manifest now and every five minutes.
func (h *Host) Watch(ctx context.Context) {
	if h == nil {
		return
	}
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		for _, p := range h.plugins {
			h.check(ctx, p)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (h *Host) check(ctx context.Context, p *plugin) {
	st := Status{ID: p.id, Checked: time.Now().UTC()}
	m, err := h.manifest(ctx, p)
	switch {
	case err != nil:
		st.Error = err.Error()
	case m.API != API:
		st.Error = fmt.Sprintf("plugin speaks api %d, host speaks %d", m.API, API)
		st.Manifest = m
	default:
		st.Up, st.Manifest = true, m
	}
	p.mu.Lock()
	was := p.st.Up
	p.st = st
	p.mu.Unlock()
	if st.Up != was || !st.Up {
		h.log.Info("plugin", "id", p.id, "host", p.base.Host, "up", st.Up, "err", st.Error)
	}
}

func (h *Host) manifest(ctx context.Context, p *plugin) (*Manifest, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.base.String()+"/manifest", nil)
	if err != nil {
		return nil, err
	}
	h.sign(req)
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, errors.New("unreachable") // the error text holds the URL; keep it out
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("manifest answered %d", resp.StatusCode)
	}
	var m Manifest
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 1<<20)).Decode(&m); err != nil {
		return nil, errors.New("manifest is not valid JSON")
	}
	if m.ID != p.id {
		return nil, fmt.Errorf("manifest id %q does not match configured id", m.ID)
	}
	return &m, nil
}

func (h *Host) sign(r *http.Request) {
	if h.token != "" {
		r.Header.Set("X-Marquee-Plugin-Token", h.token)
	}
}

// List is every configured plugin, sorted by id.
func (h *Host) List() []Status {
	if h == nil {
		return []Status{}
	}
	out := make([]Status, 0, len(h.plugins))
	for _, p := range h.plugins {
		p.mu.Lock()
		out = append(out, p.st)
		p.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Serve passes /plugins/{id}/{op}/{rest...} to the plugin as /{op}/{rest...}.
func (h *Host) Serve(w http.ResponseWriter, r *http.Request, id, op, rest string) {
	p := h.plugins[id]
	if p == nil {
		jsonError(w, http.StatusNotFound, "no plugin "+safe(id))
		return
	}
	if !knownOp(op) {
		jsonError(w, http.StatusNotFound, "unknown operation "+safe(op))
		return
	}
	p.mu.Lock()
	up, why := p.st.Up, p.st.Error
	p.mu.Unlock()
	if !up && op != "manifest" {
		// one fresh look before refusing, so a plugin started after the host works at once
		h.check(r.Context(), p)
		p.mu.Lock()
		up, why = p.st.Up, p.st.Error
		p.mu.Unlock()
		if !up {
			jsonError(w, http.StatusBadGateway, "plugin "+id+" is down: "+why)
			return
		}
	}
	for _, seg := range strings.Split(rest, "/") {
		if seg == ".." || seg == "." || strings.Contains(seg, "\\") {
			jsonError(w, http.StatusBadRequest, "bad plugin path")
			return
		}
	}
	r2 := r.Clone(r.Context())
	r2.URL.Path = "/" + op
	if rest != "" {
		r2.URL.Path += "/" + rest
	}
	r2.URL.RawPath = ""
	r2.Header.Del("Authorization") // the server token is ours, never the plugin's
	start := time.Now()
	rw := &status{ResponseWriter: w, code: http.StatusOK}
	p.proxy.ServeHTTP(rw, r2)
	// host, operation and status only: plugin paths and queries can carry tokens and stream URLs
	h.log.Debug("plugin call", "id", id, "op", op, "host", p.base.Host, "status", rw.code, "ms", time.Since(start).Milliseconds())
}

func (h *Host) newProxy(p *plugin) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(p.base)
			pr.Out.Host = p.base.Host
			h.sign(pr.Out)
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			h.log.Warn("plugin unreachable", "id", p.id, "host", p.base.Host)
			p.mu.Lock()
			p.st.Up, p.st.Error = false, "unreachable"
			p.mu.Unlock()
			jsonError(w, http.StatusBadGateway, "plugin "+p.id+" is unreachable")
		},
	}
}

func knownOp(op string) bool {
	for _, o := range Ops {
		if o == op {
			return true
		}
	}
	return false
}

// safe keeps a caller-supplied name short and printable before it is echoed.
func safe(s string) string {
	if len(s) > 32 {
		s = s[:32]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e {
			return '?'
		}
		return r
	}, s)
}

func jsonError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

type status struct {
	http.ResponseWriter
	code int
}

func (s *status) WriteHeader(c int) { s.code = c; s.ResponseWriter.WriteHeader(c) }

// Flush keeps streamed answers (sign-in polls, long lists) flowing.
func (s *status) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
