//go:build wasip1

package plugin

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/extism/go-pdk"
)

//go:wasmimport extism:host/user mq_http
func mqHTTP(uint64) uint64

//go:wasmimport extism:host/user mq_kv_get
func mqKVGet(uint64) uint64

//go:wasmimport extism:host/user mq_kv_set
func mqKVSet(uint64) uint64

//go:wasmimport extism:host/user mq_kv_delete
func mqKVDelete(uint64) uint64

//go:wasmimport extism:host/user mq_kv_list
func mqKVList(uint64) uint64

//go:wasmimport extism:host/user mq_secret
func mqSecret(uint64) uint64

//go:wasmimport extism:host/user mq_log
func mqLog(uint64) uint64

// call passes bytes to a host function and returns its answer.
func call(fn func(uint64) uint64, in []byte) []byte {
	m := pdk.AllocateBytes(in)
	defer m.Free()
	off := fn(m.Offset())
	if off == 0 {
		return nil
	}
	out := pdk.FindMemory(off)
	defer out.Free()
	return out.ReadBytes()
}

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

// Handle serves one call from the host with h, as if it came over HTTP:
// the path is /{op}/{path}, X-Marquee-Profile and X-Marquee-Client are set.
func Handle(h http.Handler) int32 {
	var in envelope
	if err := json.Unmarshal(pdk.Input(), &in); err != nil {
		pdk.SetErrorString("bad request")
		return 1
	}
	return serve(h, in)
}

// Manifest serves GET /manifest with h.
func Manifest(h http.Handler) int32 {
	return serve(h, envelope{Method: http.MethodGet, Op: "manifest"})
}

func serve(h http.Handler, in envelope) int32 {
	body, _ := base64.StdEncoding.DecodeString(in.BodyB64)
	target := "/" + in.Op
	if in.Path != "" {
		target += "/" + in.Path
	}
	if in.Query != "" {
		target += "?" + in.Query
	}
	r, err := http.NewRequest(in.Method, target, bytes.NewReader(body))
	if err != nil {
		pdk.SetErrorString("bad request")
		return 1
	}
	for k, v := range in.Headers {
		r.Header.Set(k, v)
	}
	if in.Profile != "" {
		r.Header.Set("X-Marquee-Profile", in.Profile)
	}
	if in.Client != "" {
		r.Header.Set("X-Marquee-Client", in.Client)
	}
	w := &recorder{h: http.Header{}, status: http.StatusOK}
	h.ServeHTTP(w, r)
	out := reply{Status: w.status, Headers: map[string]string{}, BodyB64: base64.StdEncoding.EncodeToString(w.b.Bytes())}
	for k := range w.h {
		out.Headers[k] = w.h.Get(k)
	}
	b, _ := json.Marshal(out)
	pdk.Output(b)
	return 0
}

type recorder struct {
	h      http.Header
	b      bytes.Buffer
	status int
	wrote  bool
}

func (w *recorder) Header() http.Header { return w.h }
func (w *recorder) Write(p []byte) (int, error) {
	w.wrote = true
	return w.b.Write(p)
}
func (w *recorder) WriteHeader(code int) {
	if !w.wrote {
		w.status, w.wrote = code, true
	}
}

// Transport is an http.RoundTripper over the host's mq_http: use it as an
// http.Client's Transport. Only https hosts in the manifest's allowed_hosts
// are reached; anything else fails with the host's reason.
var Transport http.RoundTripper = transport{}

type transport struct{}

func (transport) RoundTrip(r *http.Request) (*http.Response, error) {
	q := struct {
		Method  string            `json:"method"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
		BodyB64 string            `json:"body_b64"`
	}{Method: r.Method, URL: r.URL.String(), Headers: map[string]string{}}
	for k := range r.Header {
		q.Headers[k] = r.Header.Get(k)
	}
	if r.Body != nil {
		b, err := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if err != nil {
			return nil, err
		}
		q.BodyB64 = base64.StdEncoding.EncodeToString(b)
	}
	in, _ := json.Marshal(q)
	var a struct {
		Status  int               `json:"status"`
		Headers map[string]string `json:"headers"`
		BodyB64 string            `json:"body_b64"`
		Error   string            `json:"error"`
	}
	if err := json.Unmarshal(call(mqHTTP, in), &a); err != nil {
		return nil, errors.New("mq_http: bad answer")
	}
	if a.Error != "" {
		return nil, errors.New("mq_http: " + a.Error)
	}
	body, _ := base64.StdEncoding.DecodeString(a.BodyB64)
	resp := &http.Response{
		StatusCode: a.Status, Status: http.StatusText(a.Status), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)), Request: r,
	}
	for k, v := range a.Headers {
		resp.Header.Set(k, v)
	}
	return resp, nil
}

// KVGet reads a key from the plugin's store; nil when it is not set.
func KVGet(key string) []byte {
	b := call(mqKVGet, []byte(key))
	if len(b) == 0 {
		return nil
	}
	return b
}

// KVSet writes a key (up to 256 bytes) with a value (up to 1 MB).
func KVSet(key string, value []byte) error {
	in, _ := json.Marshal(struct {
		Key   string `json:"key"`
		Value []byte `json:"value"`
	}{key, value})
	return kvErr(call(mqKVSet, in))
}

// KVDelete removes a key.
func KVDelete(key string) error { return kvErr(call(mqKVDelete, []byte(key))) }

// KVList is every key starting with prefix.
func KVList(prefix string) []string {
	var out []string
	_ = json.Unmarshal(call(mqKVList, []byte(prefix)), &out)
	return out
}

// KVGetJSON and KVSetJSON store a value as JSON.
func KVGetJSON(key string, v any) bool {
	b := KVGet(key)
	return b != nil && json.Unmarshal(b, v) == nil
}

func KVSetJSON(key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return KVSet(key, b)
}

func kvErr(b []byte) error {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(b, &e) == nil && e.Error != "" {
		return errors.New(e.Error)
	}
	return nil
}

// Secret is a secret the manifest declares, from the server's environment
// or its admin page; "" when unset.
func Secret(id string) string { return string(call(mqSecret, []byte(id))) }

// Log writes a line to the server log. The host keeps only the host of any
// URL in msg; still, never put tokens in a log line.
func Log(level, msg string) {
	b, _ := json.Marshal(struct{ Level, Msg string }{level, msg})
	call(mqLog, b)
}

// Profile is the app profile a request is for ("default" when none).
func Profile(r *http.Request) string {
	if p := strings.TrimSpace(r.Header.Get("X-Marquee-Profile")); p != "" {
		return p
	}
	return "default"
}
