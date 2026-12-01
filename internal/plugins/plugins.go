// Package plugins is the extension host: it passes the app's requests through
// to plugins that answer the contract in docs/plugins.md.
//
// A plugin is either a WebAssembly module run inside this process (wasm.go,
// installed through registry.go from a URL, an upload or a file path), or a
// separate HTTP service known by its base URL. Both are reached the same way:
// a wasm plugin has a RoundTripper that calls the module instead of the
// network. No provider code is built into this binary.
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
	"path/filepath"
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
	Kind     string    `json:"kind"` // wasm or http
	Up       bool      `json:"up"`
	Disabled bool      `json:"disabled,omitempty"`
	SHA256   string    `json:"sha256,omitempty"`
	Error    string    `json:"error,omitempty"`
	Manifest *Manifest `json:"manifest,omitempty"`
	Checked  time.Time `json:"checked"`
}

const (
	kindHTTP = "http"
	kindWasm = "wasm"
)

type plugin struct {
	id    string
	kind  string
	base  *url.URL
	proxy *httputil.ReverseProxy
	rt    http.RoundTripper // nil: the network

	mu       sync.Mutex
	st       Status
	wasm     *wasmPlugin
	disabled bool
	stopTick context.CancelFunc
}

func (p *plugin) wasmPlugin() *wasmPlugin {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.disabled {
		return nil
	}
	return p.wasm
}

// setWasm puts a module (nil to unload) and its on/off state in place in one
// step, and runs its tick only while it is on. The old module is freed once
// calls already running on it are done with their instance.
func (p *plugin) setWasm(ctx context.Context, w *wasmPlugin, enabled bool) {
	p.mu.Lock()
	old := p.wasm
	if p.stopTick != nil {
		p.stopTick()
		p.stopTick = nil
	}
	p.wasm, p.disabled = w, !enabled
	if w != nil && enabled {
		tctx, cancel := context.WithCancel(ctx)
		p.stopTick = cancel
		go w.tick(tctx)
	}
	p.mu.Unlock()
	if old != nil && old != w {
		go func() { time.Sleep(time.Duration(maxCallS) * time.Second); old.close() }()
	}
}

// setEnabled turns the loaded module on or off; the caller holds installMu.
func (p *plugin) setEnabled(ctx context.Context, on bool) {
	p.mu.Lock()
	w := p.wasm
	p.mu.Unlock()
	p.setWasm(ctx, w, on)
}

// Host holds the configured plugins.
type Host struct {
	log        *slog.Logger
	token      string // sent to every HTTP plugin as X-Marquee-Plugin-Token
	client     *http.Client
	ctx        context.Context
	dir        string // <data>/plugins; "" when there is no data dir
	fetchToken string // bearer token for plugin downloads from GitHub
	rt         *runtime
	reg        *registry
	installMu  sync.Mutex
	secMu      sync.Mutex

	mu      sync.Mutex
	plugins map[string]*plugin
}

// Options configure New.
type Options struct {
	List       map[string]*url.URL // MARQUEE_PLUGINS, parsed
	Token      string
	FetchToken string // MARQUEE_PLUGIN_FETCH_TOKEN
	Data       string // the server's data dir; plugins live in <data>/plugins
	Log        *slog.Logger
}

// Parse reads "id=url,id=url". A URL is an HTTP plugin's base URL, or a wasm
// plugin to install: a file:// path or an http(s) URL ending in .wasm.
// An empty string means none.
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
		case err == nil && u.Scheme == "file" && strings.HasSuffix(u.Path, ".wasm"):
			if out[id] != nil {
				errs = append(errs, fmt.Sprintf("%s: listed twice", id))
			} else {
				out[id] = u
			}
		case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "":
			errs = append(errs, fmt.Sprintf("%s: not an http(s) URL or a file:// path to a .wasm", id))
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

func isWasm(u *url.URL) bool { return u.Scheme == "file" || strings.HasSuffix(u.Path, ".wasm") }

// New returns the host: HTTP plugins from the list, and every wasm plugin
// installed in <data>/plugins plus the wasm entries of the list. With none of
// either, every plugin route answers 404 and /plugins an empty list.
func New(ctx context.Context, o Options) *Host {
	h := &Host{log: o.Log, token: o.Token, fetchToken: o.FetchToken, ctx: ctx,
		client: &http.Client{Timeout: 10 * time.Second}, plugins: map[string]*plugin{}}
	if o.Data != "" {
		h.dir = filepath.Join(o.Data, "plugins")
	}
	h.rt = newRuntime(h.dir, o.Log)
	h.reg = openRegistry(h.dir, o.Log)
	wasmCfg := map[string]string{}
	for id, base := range o.List {
		if isWasm(base) {
			if h.dir == "" {
				o.Log.Error("MARQUEE_PLUGINS", "id", id, "err", "wasm plugins need DATA_DIR")
				continue
			}
			wasmCfg[id] = base.String()
			continue
		}
		p := &plugin{id: id, kind: kindHTTP, base: base, st: Status{ID: id, Kind: kindHTTP}}
		p.proxy = h.newProxy(p)
		h.plugins[id] = p
	}
	if h.dir != "" {
		// compiling takes a moment per plugin the first time: the server
		// listens meanwhile, and each plugin answers once it is loaded
		go h.loadInstalled(ctx, wasmCfg)
	}
	return h
}

func (h *Host) get(id string) *plugin {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.plugins[id]
}

func (h *Host) all() []*plugin {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*plugin, 0, len(h.plugins))
	for _, p := range h.plugins {
		out = append(out, p)
	}
	return out
}

// swap puts a freshly compiled wasm plugin in place, creating its entry the
// first time; the caller holds installMu.
func (h *Host) swap(id string, w *wasmPlugin, enabled bool) {
	h.mu.Lock()
	p := h.plugins[id]
	if p == nil {
		p = &plugin{id: id, kind: kindWasm, base: &url.URL{Scheme: "http", Host: id + ".wasm"}, st: Status{ID: id, Kind: kindWasm}}
		p.rt = transport{w: p.wasmPlugin}
		p.proxy = h.newProxy(p)
		h.plugins[id] = p
	}
	h.mu.Unlock()
	p.setWasm(h.ctx, w, enabled)
	h.check(h.ctx, p)
}

// clientFor is the HTTP client that reaches a plugin.
func (h *Host) clientFor(p *plugin, timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: p.rt}
}

// Watch reads every manifest now and every five minutes.
func (h *Host) Watch(ctx context.Context) {
	if h == nil {
		return
	}
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		for _, p := range h.all() {
			if p.kind == kindHTTP {
				h.check(ctx, p)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (h *Host) check(ctx context.Context, p *plugin) {
	st := Status{ID: p.id, Kind: p.kind, Checked: time.Now().UTC()}
	if w := p.wasmPlugin(); w != nil {
		st.SHA256 = w.sha
	}
	p.mu.Lock()
	st.Disabled = p.disabled
	p.mu.Unlock()
	if st.Disabled {
		p.mu.Lock()
		p.st = st
		p.mu.Unlock()
		return
	}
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
	resp, err := h.clientFor(p, 10*time.Second).Do(req)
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
	ps := h.all()
	out := make([]Status, 0, len(ps))
	for _, p := range ps {
		p.mu.Lock()
		out = append(out, p.st)
		p.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Serve passes /plugins/{id}/{op}/{rest...} to the plugin as /{op}/{rest...}.
func (h *Host) Serve(w http.ResponseWriter, r *http.Request, id, op, rest string) {
	p := h.get(id)
	if p == nil || p.isDisabled() {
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

func (p *plugin) isDisabled() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.disabled
}

func (h *Host) newProxy(p *plugin) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Transport: p.rt,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(p.base)
			pr.Out.Host = p.base.Host
			h.sign(pr.Out)
		},
		// a plugin answers on this server's own origin, next to /admin: its
		// pages run sandboxed (an opaque origin) and it sets no cookies
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Set-Cookie")
			resp.Header.Set("X-Content-Type-Options", "nosniff")
			resp.Header.Set("Content-Security-Policy", "sandbox allow-scripts allow-forms")
			return nil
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
