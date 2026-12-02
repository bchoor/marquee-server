package plugins

// WebAssembly plugins: a plugin is one .wasm file run inside this process on
// wazero (through the Extism SDK). It answers the same contract as an HTTP
// plugin through one export, handle, so the routes above it (Serve, Stremio,
// manifest checks) do not know the difference: a wasm plugin is reached
// through an http.RoundTripper that calls handle instead of the network.
//
// A plugin cannot touch the disk, the environment or the network. It gets
// four host functions (docs/plugins.md, "WebAssembly plugins"):
// mq_http (only to the hosts its manifest lists), mq_kv_* (its own store),
// mq_secret (only the secrets its manifest lists) and mq_log.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	extism "github.com/extism/go-sdk"
	"github.com/tetratelabs/wazero"
)

// Host ceilings: a plugin may ask for less, never more.
const (
	maxMemoryMB   = 128
	maxCallS      = 60
	defMemoryMB   = 64
	defCallS      = 30
	poolSize      = 4
	httpBodyMax   = 20 << 20
	httpTimeout   = 30 * time.Second
	kvKeyMax      = 256
	kvValueMax    = 1 << 20
	kvTotalMax    = 50 << 20
	logMsgMax     = 2 << 10
	wasmFileMax   = 64 << 20
	manifestCallS = 10
)

// WasmManifest is the manifest a wasm plugin returns from its manifest export:
// the HTTP manifest plus what the host must know before running it.
type WasmManifest struct {
	Manifest
	AllowedHosts []string     `json:"allowed_hosts,omitempty"`
	Secrets      []SecretDecl `json:"secrets,omitempty"`
	TickS        int          `json:"tick_s,omitempty"`
	Limits       struct {
		MemoryMB int `json:"memory_mb,omitempty"`
		CallS    int `json:"call_s,omitempty"`
	} `json:"limits"`
}

// SecretDecl is one secret a plugin may read with mq_secret.
type SecretDecl struct {
	ID       string `json:"id"`
	Label    string `json:"label,omitempty"`
	Optional bool   `json:"optional,omitempty"`
}

// envelope is what handle receives; reply is what it answers.
type envelope struct {
	Method  string            `json:"method"`
	Op      string            `json:"op"`
	Path    string            `json:"path"`
	Query   string            `json:"query"`
	Profile string            `json:"profile"`
	Client  string            `json:"client"`
	Headers map[string]string `json:"headers"`
	BodyB64 string            `json:"body_b64"`
}

type reply struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	BodyB64 string            `json:"body_b64"`
}

// runtime is shared by every wasm plugin: one compile cache on disk, so a
// restart does not compile each plugin again.
type runtime struct {
	cache wazero.CompilationCache
	log   *slog.Logger

	kvMu sync.Mutex
	kvs  map[string]*kvStore // one store per kv.json, shared by every version of a plugin
}

func newRuntime(dir string, log *slog.Logger) *runtime {
	rt := &runtime{log: log, kvs: map[string]*kvStore{}}
	if dir != "" {
		c, err := wazero.NewCompilationCacheWithDir(filepath.Join(dir, ".cache"))
		if err != nil {
			log.Warn("plugin compile cache off", "err", err)
		} else {
			rt.cache = c
		}
	}
	return rt
}

// kvFor is the store kept in path. An update and the version it replaces
// share it, so neither overwrites the other's writes.
func (rt *runtime) kvFor(path string) *kvStore {
	if path == "" {
		return openKV("", rt.log)
	}
	rt.kvMu.Lock()
	defer rt.kvMu.Unlock()
	if s := rt.kvs[path]; s != nil {
		return s
	}
	s := openKV(path, rt.log)
	rt.kvs[path] = s
	return s
}

// dropKV forgets a store and stops it writing, so a removed plugin's data
// stays removed while its last calls finish.
func (rt *runtime) dropKV(path string) {
	rt.kvMu.Lock()
	s := rt.kvs[path]
	delete(rt.kvs, path)
	rt.kvMu.Unlock()
	if s != nil {
		s.mu.Lock()
		s.path = ""
		s.mu.Unlock()
	}
}

// wasmPlugin is one loaded module and its pool of instances.
type wasmPlugin struct {
	id      string
	dir     string // <data>/plugins/<id>: kv.json, secrets.json
	man     *WasmManifest
	sha     string
	rt      *runtime
	code    *extism.CompiledPlugin
	pool    chan *extism.Plugin
	slots   chan struct{} // instances alive at once, idle or busy
	callTO  time.Duration
	kv      *kvStore
	secrets func(id string) string
	allowed []string
}

// compile turns wasm bytes into a ready plugin. It compiles once with the host
// ceilings to read the manifest, then again with the plugin's own limits when
// they are lower (the second compile comes from the cache).
func (rt *runtime) compile(ctx context.Context, id, dir string, wasm []byte, secrets func(string, string) string) (*wasmPlugin, error) {
	w := &wasmPlugin{id: id, dir: dir, rt: rt, sha: sha256hex(wasm)}
	if dir != "" {
		w.kv = rt.kvFor(filepath.Join(dir, "kv.json"))
	} else {
		w.kv = rt.kvFor("")
	}
	w.secrets = func(s string) string { return secrets(id, s) }

	man, err := rt.readManifest(ctx, wasm)
	if err != nil {
		return nil, err
	}
	if id != "" && man.ID != id {
		return nil, fmt.Errorf("manifest id %q does not match %q", man.ID, id)
	}
	w.id, w.man, w.allowed = man.ID, man, man.AllowedHosts
	mem, call := clamp(man.Limits.MemoryMB, defMemoryMB, maxMemoryMB), clamp(man.Limits.CallS, defCallS, maxCallS)
	w.callTO = time.Duration(call) * time.Second
	w.code, err = rt.build(ctx, wasm, mem, call, w.hostFuncs())
	if err != nil {
		return nil, err
	}
	w.pool = make(chan *extism.Plugin, poolSize)
	w.slots = make(chan struct{}, poolSize)
	return w, nil
}

// readManifest calls the manifest export with no host functions beyond stubs
// that refuse everything, so a plugin cannot do anything before it is approved.
func (rt *runtime) readManifest(ctx context.Context, wasm []byte) (*WasmManifest, error) {
	m, err := rt.readManifestOnce(ctx, wasm, rt.cache)
	if err != nil && rt.cache != nil {
		// a bad cache entry fails the same way every time: compile without it
		m, err = rt.readManifestOnce(ctx, wasm, nil)
	}
	return m, err
}

func (rt *runtime) readManifestOnce(ctx context.Context, wasm []byte, cache wazero.CompilationCache) (*WasmManifest, error) {
	code, err := rt.buildWith(ctx, wasm, maxMemoryMB, manifestCallS, refuseAll(), cache)
	if err != nil {
		return nil, err
	}
	defer code.Close(context.Background())
	inst, err := code.Instance(ctx, extism.PluginInstanceConfig{ModuleConfig: moduleConfig()})
	if err != nil {
		return nil, errors.New("plugin would not start")
	}
	defer inst.Close(context.Background())
	_, out, err := inst.CallWithContext(ctx, "manifest", nil)
	if err != nil {
		return nil, errors.New("plugin has no working manifest export")
	}
	var r reply
	if err := json.Unmarshal(out, &r); err != nil || r.Status != http.StatusOK {
		return nil, errors.New("manifest export did not answer")
	}
	body, _ := base64.StdEncoding.DecodeString(r.BodyB64)
	var m WasmManifest
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, errors.New("manifest is not valid JSON")
	}
	if !idRE.MatchString(m.ID) {
		return nil, errors.New("manifest id must be lower-case letters, digits and dashes")
	}
	for _, h := range m.AllowedHosts {
		if !hostPatternOK(h) {
			return nil, fmt.Errorf("allowed host %q is not a host name or *.name", safe(h))
		}
	}
	seen := map[string]bool{}
	for _, s := range m.Secrets {
		if !secretRE.MatchString(s.ID) {
			return nil, fmt.Errorf("secret id %q must be lower-case words joined by single dashes or underscores", safe(s.ID))
		}
		// a-b and a_b read the same environment variable
		if n := envPart(s.ID); seen[n] {
			return nil, fmt.Errorf("secret id %q clashes with another secret", safe(s.ID))
		} else {
			seen[n] = true
		}
	}
	return &m, nil
}

// build compiles with the cache, and once without it when that fails: wazero
// keeps a bad cache entry and fails on it every time.
func (rt *runtime) build(ctx context.Context, wasm []byte, memMB, callS int, funcs []extism.HostFunction) (*extism.CompiledPlugin, error) {
	code, err := rt.buildWith(ctx, wasm, memMB, callS, funcs, rt.cache)
	if err != nil && rt.cache != nil {
		if code, err = rt.buildWith(ctx, wasm, memMB, callS, funcs, nil); err == nil {
			rt.log.Warn("plugin compiled without the cache: delete <data>/plugins/.cache if this repeats")
		}
	}
	return code, err
}

func (rt *runtime) buildWith(ctx context.Context, wasm []byte, memMB, callS int, funcs []extism.HostFunction, cache wazero.CompilationCache) (*extism.CompiledPlugin, error) {
	rc := wazero.NewRuntimeConfig()
	if cache != nil {
		rc = rc.WithCompilationCache(cache)
	}
	code, err := extism.NewCompiledPlugin(ctx, extism.Manifest{
		Wasm:    []extism.Wasm{extism.WasmData{Data: wasm}},
		Memory:  &extism.ManifestMemory{MaxPages: uint32(memMB * 16)}, // 64 KiB pages
		Timeout: uint64(callS) * 1000,
	}, extism.PluginConfig{EnableWasi: true, RuntimeConfig: rc}, funcs)
	if err != nil {
		return nil, errors.New("not a usable WebAssembly plugin")
	}
	return code, nil
}

// moduleConfig gives a plugin real clocks and randomness, and nothing else:
// no files, no environment, no arguments, output discarded.
func moduleConfig() wazero.ModuleConfig {
	return wazero.NewModuleConfig().WithSysWalltime().WithSysNanotime().WithSysNanosleep().WithRandSource(rand.Reader)
}

// instance takes an idle instance, or makes one while fewer than poolSize
// are alive; past that it waits for one to come back.
func (w *wasmPlugin) instance(ctx context.Context) (*extism.Plugin, error) {
	select {
	case p := <-w.pool:
		return p, nil
	default:
	}
	select {
	case p := <-w.pool:
		return p, nil
	case w.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	p, err := w.code.Instance(ctx, extism.PluginInstanceConfig{ModuleConfig: moduleConfig()})
	if err != nil {
		<-w.slots
		return nil, err
	}
	p.SetLogger(func(l extism.LogLevel, msg string) { w.logLine(l.String(), msg) })
	return p, nil
}

func (w *wasmPlugin) release(p *extism.Plugin, ok bool) {
	if ok {
		select {
		case w.pool <- p:
			return
		default:
		}
	}
	_ = p.Close(context.Background()) // a failed instance may hold broken memory: never reuse it
	<-w.slots
}

// call runs one export with the envelope and returns the decoded reply.
func (w *wasmPlugin) call(ctx context.Context, export string, in []byte) (*reply, error) {
	p, err := w.instance(ctx)
	if err != nil {
		return nil, errors.New("plugin would not start")
	}
	_, out, err := p.CallWithContext(ctx, export, in)
	if err != nil {
		w.release(p, false)
		return nil, errors.New("plugin failed")
	}
	w.release(p, true)
	var r reply
	if err := json.Unmarshal(out, &r); err != nil || r.Status == 0 {
		return nil, errors.New("plugin failed")
	}
	return &r, nil
}

// close frees the module and its instances.
func (w *wasmPlugin) close() {
	for {
		select {
		case p := <-w.pool:
			_ = p.Close(context.Background())
		default:
			_ = w.code.Close(context.Background())
			return
		}
	}
}

// tick runs the optional tick export (token refresh and the like).
func (w *wasmPlugin) tick(ctx context.Context) {
	if w.man.TickS <= 0 {
		return
	}
	t := time.NewTicker(time.Duration(max(w.man.TickS, 60)) * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			p, err := w.instance(ctx)
			if err != nil {
				continue
			}
			if !p.FunctionExists("tick") {
				w.release(p, true)
				return
			}
			_, _, err = p.CallWithContext(ctx, "tick", nil)
			w.release(p, err == nil)
			if err != nil {
				w.rt.log.Warn("plugin tick failed", "id", w.id)
			}
		}
	}
}

// transport makes a wasm plugin look like an HTTP service to the rest of the host.
type transport struct{ w func() *wasmPlugin }

func (t transport) RoundTrip(r *http.Request) (*http.Response, error) {
	w := t.w()
	if w == nil {
		return jsonResp(r, http.StatusNotFound, "plugin is disabled"), nil
	}
	op, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	env := envelope{
		Method: r.Method, Op: op, Path: path, Query: r.URL.RawQuery,
		Profile: r.Header.Get("X-Marquee-Profile"), Client: r.Header.Get("X-Marquee-Client"),
		Headers: map[string]string{},
	}
	for _, k := range []string{"Content-Type", "Accept"} {
		if v := r.Header.Get(k); v != "" {
			env.Headers[strings.ToLower(k)] = v
		}
	}
	if r.Body != nil {
		b, err := io.ReadAll(io.LimitReader(r.Body, httpBodyMax+1))
		_ = r.Body.Close()
		if err != nil {
			return nil, err
		}
		if len(b) > httpBodyMax {
			return jsonResp(r, http.StatusRequestEntityTooLarge, "body over 20 MB"), nil
		}
		env.BodyB64 = base64.StdEncoding.EncodeToString(b)
	}
	in, _ := json.Marshal(env)
	ctx, cancel := context.WithTimeout(r.Context(), w.callTO)
	defer cancel()
	export := "handle"
	if op == "manifest" {
		export = "manifest"
	}
	rep, err := w.call(ctx, export, in)
	if err == nil && (rep.Status < 200 || rep.Status > 599) {
		err = errors.New("status out of range")
	}
	if err != nil {
		w.rt.log.Warn("plugin call failed", "id", w.id, "op", op)
		return jsonResp(r, http.StatusBadGateway, "plugin failed"), nil
	}
	body, _ := base64.StdEncoding.DecodeString(rep.BodyB64)
	resp := &http.Response{
		StatusCode: rep.Status, Status: http.StatusText(rep.Status),
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)), Request: r,
	}
	for k, v := range rep.Headers {
		resp.Header.Set(k, v)
	}
	return resp, nil
}

func jsonResp(r *http.Request, code int, msg string) *http.Response {
	b, _ := json.Marshal(map[string]string{"error": msg})
	return &http.Response{
		StatusCode: code, Status: http.StatusText(code), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": {"application/json; charset=utf-8"}},
		Body:   io.NopCloser(bytes.NewReader(b)), ContentLength: int64(len(b)), Request: r,
	}
}

/* ---------- host functions ---------- */

func hostFn(name string, fn func(ctx context.Context, in []byte) []byte) extism.HostFunction {
	return extism.NewHostFunctionWithStack(name, func(ctx context.Context, p *extism.CurrentPlugin, stack []uint64) {
		in, err := p.ReadBytes(stack[0])
		if err != nil {
			in = nil
		}
		out, err := p.WriteBytes(fn(ctx, in))
		if err != nil {
			out = 0
		}
		stack[0] = out
	}, []extism.ValueType{extism.ValueTypePTR}, []extism.ValueType{extism.ValueTypePTR})
}

var hostFuncNames = []string{"mq_http", "mq_kv_get", "mq_kv_set", "mq_kv_delete", "mq_kv_list", "mq_secret", "mq_log"}

// refuseAll is every host function answering nothing: used while the
// manifest is read, before the plugin is approved.
func refuseAll() []extism.HostFunction {
	out := make([]extism.HostFunction, 0, len(hostFuncNames))
	for _, n := range hostFuncNames {
		out = append(out, hostFn(n, func(context.Context, []byte) []byte {
			return []byte(`{"error":"not allowed while reading the manifest"}`)
		}))
	}
	return out
}

func (w *wasmPlugin) hostFuncs() []extism.HostFunction {
	return []extism.HostFunction{
		hostFn("mq_http", w.hostHTTP),
		hostFn("mq_kv_get", func(_ context.Context, k []byte) []byte { return w.kv.get(string(k)) }),
		hostFn("mq_kv_set", func(_ context.Context, in []byte) []byte {
			var kv struct {
				Key   string `json:"key"`
				Value []byte `json:"value"`
			}
			if err := json.Unmarshal(in, &kv); err != nil {
				return errJSON("bad kv_set")
			}
			if err := w.kv.set(kv.Key, kv.Value); err != nil {
				return errJSON(err.Error())
			}
			return []byte(`{}`)
		}),
		hostFn("mq_kv_delete", func(_ context.Context, k []byte) []byte {
			if err := w.kv.del(string(k)); err != nil {
				return errJSON(err.Error())
			}
			return []byte(`{}`)
		}),
		hostFn("mq_kv_list", func(_ context.Context, prefix []byte) []byte {
			b, _ := json.Marshal(w.kv.list(string(prefix)))
			return b
		}),
		hostFn("mq_secret", func(_ context.Context, id []byte) []byte {
			for _, s := range w.man.Secrets {
				if s.ID == string(id) {
					return []byte(w.secrets(s.ID))
				}
			}
			return nil
		}),
		hostFn("mq_log", func(_ context.Context, in []byte) []byte {
			var l struct{ Level, Msg string }
			if json.Unmarshal(in, &l) != nil {
				l.Msg = string(in)
			}
			w.logLine(l.Level, l.Msg)
			return nil
		}),
	}
}

type httpReq struct {
	Method  string            `json:"method"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	BodyB64 string            `json:"body_b64"`
}

type httpResp struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers,omitempty"`
	BodyB64 string            `json:"body_b64,omitempty"`
	Error   string            `json:"error,omitempty"`
}

func (w *wasmPlugin) hostHTTP(ctx context.Context, in []byte) []byte {
	var q httpReq
	if err := json.Unmarshal(in, &q); err != nil {
		return mustJSON(httpResp{Error: "bad request"})
	}
	u, err := url.Parse(q.URL)
	if err != nil || u.Scheme != "https" || !w.allowedHost(u.Hostname()) {
		host := ""
		if u != nil {
			host = u.Hostname()
		}
		w.rt.log.Warn("plugin http refused", "id", w.id, "host", safe(host))
		return mustJSON(httpResp{Error: "host not allowed: " + safe(host)})
	}
	body, _ := base64.StdEncoding.DecodeString(q.BodyB64)
	if q.Method == "" {
		q.Method = http.MethodGet
	}
	ctx, cancel := context.WithTimeout(ctx, httpTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, q.Method, u.String(), bytes.NewReader(body))
	if err != nil {
		return mustJSON(httpResp{Error: "bad request"})
	}
	for k, v := range q.Headers {
		req.Header.Set(k, v)
	}
	client := &http.Client{CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		if r.URL.Scheme != "https" || !w.allowedHost(r.URL.Hostname()) {
			return errors.New("redirect to a host not allowed: " + safe(r.URL.Hostname()))
		}
		return nil
	}}
	resp, err := client.Do(req)
	if err != nil {
		var ue *url.Error
		msg := "request failed"
		if errors.As(err, &ue) && strings.Contains(ue.Err.Error(), "not allowed") {
			msg = ue.Err.Error()
		}
		w.rt.log.Info("plugin http failed", "id", w.id, "host", u.Hostname(), "why", failReason(ctx, err))
		return mustJSON(httpResp{Error: msg})
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, httpBodyMax+1))
	if err != nil || len(b) > httpBodyMax {
		return mustJSON(httpResp{Error: "answer too large or cut off"})
	}
	out := httpResp{Status: resp.StatusCode, Headers: map[string]string{}, BodyB64: base64.StdEncoding.EncodeToString(b)}
	for k := range resp.Header {
		out.Headers[strings.ToLower(k)] = resp.Header.Get(k)
	}
	w.rt.log.Debug("plugin http", "id", w.id, "host", u.Hostname(), "status", resp.StatusCode)
	return mustJSON(out)
}

// failReason names why a plugin's request got no answer, in a few fixed words
// (never the error text itself, which can carry the link)
func failReason(ctx context.Context, err error) string {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "timed out after " + httpTimeout.String()
	case errors.Is(ctx.Err(), context.Canceled):
		return "caller gave up (the TV's request ended)"
	}
	var dns *net.DNSError
	var op *net.OpError
	switch {
	case errors.As(err, &dns):
		return "name lookup failed"
	case errors.Is(err, syscall.ECONNRESET):
		return "connection reset"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "connection closed early"
	case strings.Contains(err.Error(), "tls:") || strings.Contains(err.Error(), "x509:"):
		return "TLS failed"
	case strings.Contains(err.Error(), "not allowed"), strings.Contains(err.Error(), "too many redirects"):
		return "redirect refused"
	case errors.As(err, &op):
		return "network error (" + op.Op + ")"
	}
	return "other"
}

func (w *wasmPlugin) allowedHost(h string) bool {
	h = strings.ToLower(h)
	for _, a := range w.allowed {
		a = strings.ToLower(a)
		if s, ok := strings.CutPrefix(a, "*."); ok {
			if strings.HasSuffix(h, "."+s) {
				return true
			}
		} else if h == a {
			return true
		}
	}
	return false
}

// secretRE: words joined by single dashes or underscores, so "__" never
// appears in a secret's environment name (see secretEnv).
var secretRE = regexp.MustCompile(`^[a-z0-9]+([_-][a-z0-9]+)*$`)

var hostPatRE = regexp.MustCompile(`^(\*\.)?[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// hostPatternOK takes a host name or *.name, never an address: the last
// label must hold a letter, so 10.0.0.1 and *.0.0.1 are refused.
func hostPatternOK(h string) bool {
	h = strings.ToLower(h)
	if len(h) > 253 || !hostPatRE.MatchString(h) {
		return false
	}
	last := h[strings.LastIndex(h, ".")+1:]
	return strings.ContainsAny(last, "abcdefghijklmnopqrstuvwxyz")
}

// urlRE finds URLs in a plugin's log line; each is cut to its host.
var urlRE = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s"'<>]+`)

// redact keeps only the host of every URL in s.
func redact(s string) string {
	return urlRE.ReplaceAllStringFunc(s, func(m string) string {
		if u, err := url.Parse(m); err == nil && u.Host != "" {
			return u.Scheme + "://" + u.Hostname() + "/…"
		}
		return "[url]"
	})
}

func (w *wasmPlugin) logLine(level, msg string) {
	if len(msg) > logMsgMax {
		msg = msg[:logMsgMax] + " …(cut)"
	}
	msg = redact(msg)
	switch strings.ToLower(level) {
	case "error":
		w.rt.log.Error("plugin", "id", w.id, "msg", msg)
	case "warn", "warning":
		w.rt.log.Warn("plugin", "id", w.id, "msg", msg)
	case "debug", "trace":
		w.rt.log.Debug("plugin", "id", w.id, "msg", msg)
	default:
		w.rt.log.Info("plugin", "id", w.id, "msg", msg)
	}
}

/* ---------- key-value store ---------- */

// kvStore is a plugin's own store: one JSON file, mode 600, written whole
// and atomically on every change. Values are bytes (base64 in the file).
type kvStore struct {
	path string
	mu   sync.Mutex
	m    map[string][]byte
	size int
}

func openKV(path string, log *slog.Logger) *kvStore {
	s := &kvStore{path: path, m: map[string][]byte{}}
	if path != "" {
		if b, err := os.ReadFile(path); err == nil {
			if err := json.Unmarshal(b, &s.m); err != nil {
				s.m = map[string][]byte{}
				moveAside(path, log)
			}
		}
	}
	for k, v := range s.m {
		s.size += len(k) + len(v)
	}
	return s
}

func (s *kvStore) get(k string) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[k]
}

func (s *kvStore) set(k string, v []byte) error {
	if k == "" || len(k) > kvKeyMax {
		return errors.New("key must be 1 to 256 bytes")
	}
	if len(v) > kvValueMax {
		return errors.New("value over 1 MB")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	old, had := s.m[k]
	grow := len(v) - len(old)
	if !had {
		grow += len(k)
	}
	if s.size+grow > kvTotalMax {
		return errors.New("store over 50 MB")
	}
	s.m[k] = append([]byte(nil), v...)
	s.size += grow
	return s.save()
}

func (s *kvStore) del(k string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.m[k]; ok {
		s.size -= len(k) + len(v)
		delete(s.m, k)
		return s.save()
	}
	return nil
}

func (s *kvStore) list(prefix string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []string{}
	for k := range s.m {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out
}

func (s *kvStore) save() error {
	if s.path == "" {
		return nil
	}
	b, err := json.Marshal(s.m)
	if err != nil {
		return err
	}
	return writeFileAtomic(s.path, b, 0o600)
}

/* ---------- helpers ---------- */

// writeFileAtomic writes a temp file of its own beside path, syncs it, and
// renames it into place, so two writers never share a temp file.
func writeFileAtomic(path string, b []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(b)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// moveAside keeps a file that would not parse as <name>.corrupt-<time>, so
// the next write does not silently replace it.
func moveAside(path string, log *slog.Logger) {
	to := path + ".corrupt-" + time.Now().UTC().Format("20060102T150405")
	if err := os.Rename(path, to); err != nil {
		log.Error("plugin state file unreadable and could not be moved aside", "file", filepath.Base(path), "err", err)
		return
	}
	log.Error("plugin state file unreadable: kept aside, starting empty", "file", filepath.Base(path), "kept", filepath.Base(to))
}

func clamp(v, def, ceil int) int {
	if v <= 0 {
		v = def
	}
	return min(v, ceil)
}

func errJSON(msg string) []byte { return mustJSON(map[string]string{"error": msg}) }

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}
