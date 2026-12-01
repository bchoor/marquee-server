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
	"log/slog"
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
	ID             string            `json:"id"`
	Source         string            `json:"source"` // URL, file:// path, or "upload"
	Version        string            `json:"version"`
	SHA256         string            `json:"sha256"`
	Enabled        bool              `json:"enabled"`
	GrantedHosts   []string          `json:"granted_hosts"`
	GrantedSecrets []string          `json:"granted_secrets"`
	InstalledAt    time.Time         `json:"installed_at"`
	FromConfig     bool              `json:"from_config,omitempty"`   // listed in MARQUEE_PLUGINS
	Labels         map[string]string `json:"secret_labels,omitempty"` // secret id to label, for the admin page while the plugin is off
	Prev           *Prev             `json:"prev,omitempty"`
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
	// Warnings need the second confirm: the source changed, or a new
	// install takes over the store and secrets a removed plugin left.
	Warnings []string `json:"warnings"`
}

type registry struct {
	dir string
	mu  sync.Mutex
	e   map[string]*Entry
}

func openRegistry(dir string, log *slog.Logger) *registry {
	r := &registry{dir: dir, e: map[string]*Entry{}}
	if dir == "" {
		return r
	}
	var list []*Entry
	path := filepath.Join(dir, "registry.json")
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &list); err != nil {
			list = nil
			moveAside(path, log)
		}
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
		// the token goes to GitHub only, and only over https
		if h.fetchToken != "" && u.Scheme == "https" && (u.Hostname() == "github.com" || strings.HasSuffix(u.Hostname(), ".github.com") || u.Hostname() == "objects.githubusercontent.com") {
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
	if p := h.get(m.ID); p != nil && p.kind == kindHTTP {
		return nil, fmt.Errorf("id %q is already used by an HTTP plugin", m.ID)
	}
	sum := sha256hex(b)
	staging := filepath.Join(h.dir, ".staging")
	pruneStaging(staging)
	if err := writeFileAtomic(filepath.Join(staging, sum+".wasm"), b, 0o600); err != nil {
		return nil, errors.New("could not stage the file")
	}
	c := &Check{Staged: sum, SHA256: sum, Manifest: m, Source: source}
	var hosts, secrets []string
	if e := h.reg.get(m.ID); e != nil {
		c.UpdateOf, hosts, secrets = e.Version, e.GrantedHosts, e.GrantedSecrets
	}
	c.NewHosts = missing(m.AllowedHosts, hosts)
	c.NewSecrets = missing(secretIDs(m), secrets)
	c.Warnings = h.warnings(m.ID, source)
	return c, nil
}

// warnings are what the admin must see before an install that could hand one
// plugin's data to another: a different source, or data a removed plugin left.
func (h *Host) warnings(id, source string) []string {
	out := []string{}
	if e := h.reg.get(id); e != nil {
		if e.Source != source {
			out = append(out, "it comes from a different source than the installed version ("+describeSource(e.Source)+")")
		}
		return out
	}
	for _, f := range []string{"kv.json", "secrets.json"} {
		if _, err := os.Stat(filepath.Join(h.pluginDir(id), f)); err == nil {
			out = append(out, "it takes over the saved data and secrets a removed plugin with this id left")
			break
		}
	}
	return out
}

// describeSource names a source without its path or query, which can hold tokens.
func describeSource(s string) string {
	if s == "upload" || s == "" {
		return "an uploaded file"
	}
	if u, err := url.Parse(s); err == nil && u.Scheme == "file" {
		return "a file on the server"
	} else if err == nil && u.Host != "" {
		return u.Hostname()
	}
	return "another source"
}

// pruneStaging drops checked files that were never installed, after an hour.
func pruneStaging(dir string) {
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if i, err := e.Info(); err == nil && time.Since(i.ModTime()) > time.Hour {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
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
// or the install has warnings, and the admin has not confirmed them yet.
var ErrConfirm = errors.New("this install needs a second confirm")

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
	if !confirmNew && (len(h.warnings(m.ID, source)) > 0 ||
		old != nil && (len(missing(m.AllowedHosts, old.GrantedHosts)) > 0 || len(missing(secretIDs(m), old.GrantedSecrets)) > 0)) {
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
		FromConfig: fromConfig || (old != nil && old.FromConfig), Labels: secretLabels(m),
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
	if sha256hex(prev) != e.Prev.SHA256 {
		return nil, errors.New("the earlier version's file does not match the registry: install it again instead")
	}
	cur, _ := os.ReadFile(curPath)
	w, err := h.rt.compile(ctx, id, dir, prev, h.secret)
	if err != nil {
		return nil, err
	}
	w.allowed = e.Prev.GrantedHosts // what the admin granted that version, whatever the file says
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
	ne.InstalledAt, ne.Labels = time.Now().UTC(), secretLabels(w.man)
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
	h.installMu.Lock()
	defer h.installMu.Unlock()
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
		p.setEnabled(h.ctx, on) // off also stops its tick
		h.check(h.ctx, p)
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
		p.setWasm(h.ctx, nil, false)
	}
	dir := h.pluginDir(id)
	if dropData {
		h.rt.dropKV(filepath.Join(dir, "kv.json")) // calls still finishing must not write it back
	}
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
// (MARQUEE_PLUGIN_<ID>__<SECRET>, rendered from BWS) wins over a value typed
// on the admin page.
func (h *Host) secret(id, name string) string {
	if v := os.Getenv(secretEnv(id, name)); v != "" {
		return v
	}
	return h.adminSecrets(id)[name]
}

// secretEnv is the variable a secret is read from. Ids hold no "_" and
// secret names never hold "__", so the double underscore splits the two
// unambiguously: plugin foo-bar's token and plugin foo's bar_token differ
// (MARQUEE_PLUGIN_FOO_BAR__TOKEN, MARQUEE_PLUGIN_FOO__BAR_TOKEN).
func secretEnv(id, name string) string {
	return "MARQUEE_PLUGIN_" + envPart(id) + "__" + envPart(name)
}

func envPart(s string) string { return strings.ToUpper(strings.ReplaceAll(s, "-", "_")) }

func secretLabels(m *WasmManifest) map[string]string {
	out := map[string]string{}
	for _, s := range m.Secrets {
		out[s.ID] = s.Label
	}
	return out
}

func (h *Host) adminSecrets(id string) map[string]string {
	m := map[string]string{}
	if h.dir == "" {
		return m
	}
	path := filepath.Join(h.pluginDir(id), "secrets.json")
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &m); err != nil {
			m = map[string]string{}
			moveAside(path, h.log)
		}
	}
	return m
}

// declared is the secrets a plugin may read: from the running module, or
// from the registry while it is off or would not load.
func (h *Host) declared(id string) ([]SecretDecl, error) {
	if p := h.get(id); p != nil {
		p.mu.Lock()
		w := p.wasm
		p.mu.Unlock()
		if w != nil {
			return w.man.Secrets, nil
		}
	}
	e := h.reg.get(id)
	if e == nil {
		return nil, errors.New("no installed plugin " + safe(id))
	}
	out := make([]SecretDecl, 0, len(e.GrantedSecrets))
	for _, s := range e.GrantedSecrets {
		out = append(out, SecretDecl{ID: s, Label: e.Labels[s]})
	}
	return out, nil
}

// SecretState says, per declared secret, whether it is set and where from.
// Values never leave the server.
func (h *Host) SecretState(id string) ([]map[string]any, error) {
	decl, err := h.declared(id)
	if err != nil {
		return nil, err
	}
	admin := h.adminSecrets(id)
	out := []map[string]any{}
	for _, s := range decl {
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
	decl, err := h.declared(id)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(decl, func(s SecretDecl) bool { return s.ID == name }) {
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
		ne, err := h.install(ctx, b, src, true, true, nil)
		if err != nil {
			h.log.Error("plugin from MARQUEE_PLUGINS", "id", id, "err", err)
			continue
		}
		if ne.ID != id {
			h.log.Warn("MARQUEE_PLUGINS id differs from the manifest id: use the manifest id", "listed", id, "manifest", ne.ID)
		}
	}
	for _, e := range h.Entries() {
		h.loadOne(ctx, e.ID)
	}
}

// loadOne starts an installed plugin that is not running yet. It holds
// installMu and reads the entry again, so an install, rollback or remove made
// from the admin page while the server was starting is never undone.
func (h *Host) loadOne(ctx context.Context, id string) {
	h.installMu.Lock()
	defer h.installMu.Unlock()
	e := h.reg.get(id)
	if e == nil || h.get(id) != nil {
		return // removed, or installed meanwhile
	}
	start := time.Now()
	b, err := os.ReadFile(filepath.Join(h.pluginDir(id), "plugin.wasm"))
	if err != nil {
		h.log.Error("plugin file missing", "id", id)
		return
	}
	if sha256hex(b) != e.SHA256 {
		h.log.Error("plugin file does not match the registry: not loaded", "id", id)
		return
	}
	w, err := h.rt.compile(ctx, id, h.pluginDir(id), b, h.secret)
	if err != nil {
		h.log.Error("plugin would not load", "id", id, "err", err)
		return
	}
	w.allowed = e.GrantedHosts // only what the admin granted, whatever the file now says
	h.swap(id, w, e.Enabled)
	h.log.Info("plugin loaded", "id", id, "version", e.Version, "ms", time.Since(start).Milliseconds())
}
