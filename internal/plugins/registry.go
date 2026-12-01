package plugins

// The plugin registry: wasm plugins installed into <data>/plugins, from a URL,
// an uploaded file or a file path, with no restart. Layout:
//
//	<data>/plugins/registry.json       what is installed and what it may do
//	<data>/plugins/<id>/plugin.wasm    the running version
//	<data>/plugins/<id>/plugin.prev.wasm  the version before, for rollback
//	<data>/plugins/<id>/kv.json        the plugin's own store (mode 600)
//	<data>/plugins/<id>/secrets.json   secrets typed on the admin page (mode 600)
//	<data>/plugins/.staging/<sha>.wasm checked, not yet installed
//	<data>/plugins/.cache/             compiled code, so a restart is fast

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Entry is one installed wasm plugin in registry.json.
type Entry struct {
	ID             string    `json:"id"`
	Source         string    `json:"source"` // URL, file:// path, or "upload"
	Version        string    `json:"version"`
	SHA256         string    `json:"sha256"`
	Enabled        bool      `json:"enabled"`
	GrantedHosts   []string  `json:"granted_hosts"`
	GrantedSecrets []string  `json:"granted_secrets"`
	InstalledAt    time.Time `json:"installed_at"`
	FromConfig     bool      `json:"from_config,omitempty"` // listed in MARQUEE_PLUGINS
	Prev           *Prev     `json:"prev,omitempty"`
}

// Prev is the version rollback goes back to.
type Prev struct {
	Version        string   `json:"version"`
	SHA256         string   `json:"sha256"`
	GrantedHosts   []string `json:"granted_hosts"`
	GrantedSecrets []string `json:"granted_secrets"`
}

// Check is what the admin page shows before Install.
type Check struct {
	Staged     string        `json:"staged"` // sha256, passed back to Install
	SHA256     string        `json:"sha256"`
	Manifest   *WasmManifest `json:"manifest"`
	UpdateOf   string        `json:"update_of,omitempty"` // installed version, when this is an update
	NewHosts   []string      `json:"new_hosts"`           // hosts not granted before (all of them for a new plugin)
	NewSecrets []string      `json:"new_secrets"`
	Source     string        `json:"source"`
}

type registry struct {
	dir string
	mu  sync.Mutex
	e   map[string]*Entry
}

func openRegistry(dir string) *registry {
	r := &registry{dir: dir, e: map[string]*Entry{}}
	if dir == "" {
		return r
	}
	var list []*Entry
	if b, err := os.ReadFile(filepath.Join(dir, "registry.json")); err == nil {
		_ = json.Unmarshal(b, &list)
	}
	for _, e := range list {
		if idRE.MatchString(e.ID) {
			r.e[e.ID] = e
		}
	}
	return r
}

// save writes registry.json; the caller holds r.mu.
func (r *registry) save() error {
	if r.dir == "" {
		return nil
	}
	list := make([]*Entry, 0, len(r.e))
	for _, e := range r.e {
		list = append(list, e)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(r.dir, "registry.json"), b, 0o600)
}

func (r *registry) get(id string) *Entry {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e := r.e[id]; e != nil {
		c := *e
		return &c
	}
	return nil
}

func (h *Host) pluginDir(id string) string { return filepath.Join(h.dir, id) }

// fetch reads wasm bytes from a URL or a file:// path.
func (h *Host) fetch(ctx context.Context, source string) ([]byte, error) {
	u, err := url.Parse(source)
	if err != nil {
		return nil, errors.New("not a URL or file path")
	}
	switch u.Scheme {
	case "file":
		f, err := os.Open(u.Path)
		if err != nil {
			return nil, errors.New("cannot read that file")
		}
		defer f.Close()
		return readWasm(f)
	case "https", "http":
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
		if err != nil {
			return nil, err
		}
		if h.fetchToken != "" && (u.Hostname() == "github.com" || strings.HasSuffix(u.Hostname(), ".github.com") || u.Hostname() == "objects.githubusercontent.com") {
			req.Header.Set("Authorization", "Bearer "+h.fetchToken)
			if u.Hostname() == "api.github.com" {
				req.Header.Set("Accept", "application/octet-stream")
			}
		}
		c := &http.Client{Timeout: 2 * time.Minute}
		resp, err := c.Do(req)
		if err != nil {
			return nil, errors.New("download failed from " + u.Hostname())
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("download from %s answered %d", u.Hostname(), resp.StatusCode)
		}
		return readWasm(resp.Body)
	}
	return nil, errors.New("source must be https://, http:// or file://")
}

func readWasm(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, wasmFileMax+1))
	if err != nil {
		return nil, errors.New("could not read the file")
	}
	if len(b) > wasmFileMax {
		return nil, errors.New("file over 64 MB")
	}
	if len(b) < 8 || string(b[:4]) != "\x00asm" {
		return nil, errors.New("not a WebAssembly file")
	}
	return b, nil
}

func sha256hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// CheckSource downloads or reads a plugin and reads its manifest, without
// running anything else. The bytes are staged under their sha256.
func (h *Host) CheckSource(ctx context.Context, source string) (*Check, error) {
	b, err := h.fetch(ctx, source)
	if err != nil {
		return nil, err
	}
	return h.CheckBytes(ctx, b, source)
}

// CheckBytes is CheckSource for an uploaded file.
func (h *Host) CheckBytes(ctx context.Context, b []byte, source string) (*Check, error) {
	if h.dir == "" {
		return nil, errors.New("installing plugins needs DATA_DIR")
	}
	if _, err := readWasm(strings.NewReader(string(b))); err != nil {
		return nil, err
	}
	m, err := h.rt.readManifest(ctx, b)
	if err != nil {
		return nil, err
	}
	sum := sha256hex(b)
	if err := writeFileAtomic(filepath.Join(h.dir, ".staging", sum+".wasm"), b, 0o600); err != nil {
		return nil, errors.New("could not stage the file")
	}
	c := &Check{Staged: sum, SHA256: sum, Manifest: m, Source: source}
	if p := h.get(m.ID); p != nil && p.kind == kindHTTP {
		return nil, fmt.Errorf("id %q is already used by an HTTP plugin", m.ID)
	}
	var hosts, secrets []string
	if e := h.reg.get(m.ID); e != nil {
		c.UpdateOf, hosts, secrets = e.Version, e.GrantedHosts, e.GrantedSecrets
	}
	c.NewHosts = missing(m.AllowedHosts, hosts)
	c.NewSecrets = missing(secretIDs(m), secrets)
	return c, nil
}

func missing(want, have []string) []string {
	out := []string{}
	for _, w := range want {
		if !slices.Contains(have, w) {
			out = append(out, w)
		}
	}
	return out
}

func secretIDs(m *WasmManifest) []string {
	out := make([]string, 0, len(m.Secrets))
	for _, s := range m.Secrets {
		out = append(out, s.ID)
	}
	return out
}

// ErrConfirm means an update asks for hosts or secrets not granted before,
// and the admin has not confirmed them yet.
var ErrConfirm = errors.New("this update asks for new permissions: confirm them")

// Install makes a staged plugin live. An update that asks for hosts or
// secrets not granted before needs confirmNew. The running version keeps
// serving until the new one is ready, and is kept for rollback.
func (h *Host) Install(ctx context.Context, staged string, source string, confirmNew bool) (*Entry, error) {
	if len(staged) != 64 || strings.Trim(staged, "0123456789abcdef") != "" {
		return nil, errors.New("unknown staged plugin")
	}
	path := filepath.Join(h.dir, ".staging", staged+".wasm")
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("unknown staged plugin: check it again")
	}
	return h.install(ctx, b, source, confirmNew, false, func() { _ = os.Remove(path) })
}

func (h *Host) install(ctx context.Context, b []byte, source string, confirmNew, fromConfig bool, done func()) (*Entry, error) {
	h.installMu.Lock()
	defer h.installMu.Unlock()
	m, err := h.rt.readManifest(ctx, b)
	if err != nil {
		return nil, err
	}
	if p := h.get(m.ID); p != nil && p.kind == kindHTTP {
		return nil, fmt.Errorf("id %q is already used by an HTTP plugin", m.ID)
	}
	old := h.reg.get(m.ID)
	if old != nil && !confirmNew && (len(missing(m.AllowedHosts, old.GrantedHosts)) > 0 || len(missing(secretIDs(m), old.GrantedSecrets)) > 0) {
		return nil, ErrConfirm
	}
	dir := h.pluginDir(m.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	w, err := h.rt.compile(ctx, m.ID, dir, b, h.secret)
	if err != nil {
		return nil, err
	}
	cur := filepath.Join(dir, "plugin.wasm")
	if old != nil {
		if prev, err := os.ReadFile(cur); err == nil {
			if err := writeFileAtomic(filepath.Join(dir, "plugin.prev.wasm"), prev, 0o600); err != nil {
				w.close()
				return nil, err
			}
		}
	}
	if err := writeFileAtomic(cur, b, 0o600); err != nil {
		w.close()
		return nil, err
	}
	e := &Entry{
		ID: m.ID, Source: source, Version: m.Version, SHA256: w.sha, Enabled: true,
		GrantedHosts: m.AllowedHosts, GrantedSecrets: secretIDs(m), InstalledAt: time.Now().UTC(),
		FromConfig: fromConfig || (old != nil && old.FromConfig),
	}
	if old != nil {
		e.Enabled = old.Enabled
		e.Prev = &Prev{Version: old.Version, SHA256: old.SHA256, GrantedHosts: old.GrantedHosts, GrantedSecrets: old.GrantedSecrets}
	}
	h.reg.mu.Lock()
	h.reg.e[m.ID] = e
	err = h.reg.save()
	h.reg.mu.Unlock()
	if err != nil {
		w.close()
		return nil, err
	}
	h.swap(m.ID, w, e.Enabled)
	if done != nil {
		done()
	}
	h.log.Info("plugin installed", "id", m.ID, "version", m.Version, "sha256", w.sha[:12])
	c := *e
	return &c, nil
}

// Rollback swaps back to the previous version.
func (h *Host) Rollback(ctx context.Context, id string) (*Entry, error) {
	h.installMu.Lock()
	defer h.installMu.Unlock()
	e := h.reg.get(id)
	if e == nil || e.Prev == nil {
		return nil, errors.New("no earlier version to go back to")
	}
	dir := h.pluginDir(id)
	prevPath, curPath := filepath.Join(dir, "plugin.prev.wasm"), filepath.Join(dir, "plugin.wasm")
	prev, err := os.ReadFile(prevPath)
	if err != nil {
		return nil, errors.New("the earlier version's file is missing")
	}
	cur, _ := os.ReadFile(curPath)
	w, err := h.rt.compile(ctx, id, dir, prev, h.secret)
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(curPath, prev, 0o600); err != nil {
		w.close()
		return nil, err
	}
	if cur != nil {
		_ = writeFileAtomic(prevPath, cur, 0o600)
	}
	ne := *e
	ne.Version, ne.SHA256, ne.GrantedHosts, ne.GrantedSecrets = e.Prev.Version, e.Prev.SHA256, e.Prev.GrantedHosts, e.Prev.GrantedSecrets
	ne.Prev = &Prev{Version: e.Version, SHA256: e.SHA256, GrantedHosts: e.GrantedHosts, GrantedSecrets: e.GrantedSecrets}
	ne.InstalledAt = time.Now().UTC()
	h.reg.mu.Lock()
	h.reg.e[id] = &ne
	err = h.reg.save()
	h.reg.mu.Unlock()
	if err != nil {
		w.close()
		return nil, err
	}
	h.swap(id, w, ne.Enabled)
	h.log.Info("plugin rolled back", "id", id, "version", ne.Version)
	return &ne, nil
}

// SetEnabled turns a wasm plugin on or off. Off answers 404 everywhere.
func (h *Host) SetEnabled(id string, on bool) error {
	h.reg.mu.Lock()
	e := h.reg.e[id]
	if e == nil {
		h.reg.mu.Unlock()
		return errors.New("no installed plugin " + safe(id))
	}
	e.Enabled = on
	err := h.reg.save()
	h.reg.mu.Unlock()
	if err != nil {
		return err
	}
	if p := h.get(id); p != nil {
		p.mu.Lock()
		p.disabled = !on
		p.mu.Unlock()
		if on {
			h.check(context.Background(), p)
		}
	}
	return nil
}

// Remove uninstalls a wasm plugin. Its store and secrets are kept unless
// dropData is set.
func (h *Host) Remove(id string, dropData bool) error {
	h.installMu.Lock()
	defer h.installMu.Unlock()
	h.reg.mu.Lock()
	if h.reg.e[id] == nil {
		h.reg.mu.Unlock()
		return errors.New("no installed plugin " + safe(id))
	}
	delete(h.reg.e, id)
	err := h.reg.save()
	h.reg.mu.Unlock()
	if err != nil {
		return err
	}
	h.mu.Lock()
	p := h.plugins[id]
	delete(h.plugins, id)
	h.mu.Unlock()
	if p != nil {
		p.setWasm(nil)
	}
	dir := h.pluginDir(id)
	_ = os.Remove(filepath.Join(dir, "plugin.wasm"))
	_ = os.Remove(filepath.Join(dir, "plugin.prev.wasm"))
	if dropData {
		_ = os.RemoveAll(dir)
	}
	return nil
}

// Entries is every installed wasm plugin.
func (h *Host) Entries() []Entry {
	h.reg.mu.Lock()
	defer h.reg.mu.Unlock()
	out := make([]Entry, 0, len(h.reg.e))
	for _, e := range h.reg.e {
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

/* ---------- secrets ---------- */

// secret is the value a plugin's mq_secret gets: the environment
// (MARQUEE_PLUGIN_<ID>_<SECRET>, rendered from BWS) wins over a value typed
// on the admin page.
func (h *Host) secret(id, name string) string {
	if v := os.Getenv(secretEnv(id, name)); v != "" {
		return v
	}
	return h.adminSecrets(id)[name]
}

func secretEnv(id, name string) string {
	up := func(s string) string { return strings.ToUpper(strings.ReplaceAll(s, "-", "_")) }
	return "MARQUEE_PLUGIN_" + up(id) + "_" + up(name)
}

func (h *Host) adminSecrets(id string) map[string]string {
	m := map[string]string{}
	if h.dir == "" {
		return m
	}
	if b, err := os.ReadFile(filepath.Join(h.pluginDir(id), "secrets.json")); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	return m
}

// SecretState says, per declared secret, whether it is set and where from.
// Values never leave the server.
func (h *Host) SecretState(id string) ([]map[string]any, error) {
	p := h.get(id)
	if p == nil || p.wasmPlugin() == nil {
		return nil, errors.New("no running wasm plugin " + safe(id))
	}
	admin := h.adminSecrets(id)
	out := []map[string]any{}
	for _, s := range p.wasmPlugin().man.Secrets {
		from := ""
		switch {
		case os.Getenv(secretEnv(id, s.ID)) != "":
			from = "env"
		case admin[s.ID] != "":
			from = "admin"
		}
		out = append(out, map[string]any{"id": s.ID, "label": s.Label, "optional": s.Optional, "set": from != "", "from": from, "env": secretEnv(id, s.ID)})
	}
	return out, nil
}

// SetSecret stores (or, with "", clears) a secret typed on the admin page.
func (h *Host) SetSecret(id, name, value string) error {
	p := h.get(id)
	if p == nil || p.wasmPlugin() == nil {
		return errors.New("no running wasm plugin " + safe(id))
	}
	if !slices.Contains(secretIDs(p.wasmPlugin().man), name) {
		return errors.New("the plugin does not declare secret " + safe(name))
	}
	h.secMu.Lock()
	defer h.secMu.Unlock()
	m := h.adminSecrets(id)
	if value == "" {
		delete(m, name)
	} else {
		m[name] = value
	}
	b, _ := json.Marshal(m)
	return writeFileAtomic(filepath.Join(h.pluginDir(id), "secrets.json"), b, 0o600)
}

/* ---------- start-up ---------- */

// loadInstalled starts every enabled plugin in the registry, and installs
// wasm entries from MARQUEE_PLUGINS that are new or whose file changed.
func (h *Host) loadInstalled(ctx context.Context, fromConfig map[string]string) {
	for id, src := range fromConfig {
		e := h.reg.get(id)
		if e != nil && e.Source == src && !strings.HasPrefix(src, "file://") {
			continue // a URL is fetched once; update it from the admin page
		}
		b, err := h.fetch(ctx, src)
		if err != nil {
			h.log.Error("plugin from MARQUEE_PLUGINS", "id", id, "err", err)
			continue
		}
		if e != nil && e.SHA256 == sha256hex(b) {
			continue
		}
		if _, err := h.install(ctx, b, src, true, true, nil); err != nil {
			h.log.Error("plugin from MARQUEE_PLUGINS", "id", id, "err", err)
		}
	}
	for _, e := range h.Entries() {
		if h.get(e.ID) != nil {
			continue // just installed above
		}
		start := time.Now()
		b, err := os.ReadFile(filepath.Join(h.pluginDir(e.ID), "plugin.wasm"))
		if err != nil {
			h.log.Error("plugin file missing", "id", e.ID)
			continue
		}
		w, err := h.rt.compile(ctx, e.ID, h.pluginDir(e.ID), b, h.secret)
		if err != nil {
			h.log.Error("plugin would not load", "id", e.ID, "err", err)
			continue
		}
		w.allowed = e.GrantedHosts // only what the admin granted, whatever the file now says
		h.swap(e.ID, w, e.Enabled)
		h.log.Info("plugin loaded", "id", e.ID, "version", e.Version, "ms", time.Since(start).Milliseconds())
	}
}
