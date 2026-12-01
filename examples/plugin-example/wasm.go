//go:build wasip1

// The same plugin as a WebAssembly module (spike for the WASM plugin design).
// Build: GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o example.wasm ./examples/plugin-example
package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"

	"github.com/extism/go-pdk"
)

// request and response are the envelope the host passes to handle.
type request struct {
	Method  string            `json:"method"`
	Op      string            `json:"op"`
	Path    string            `json:"path"`
	Query   string            `json:"query"`
	Profile string            `json:"profile"`
	Client  string            `json:"client"`
	Headers map[string]string `json:"headers"`
	BodyB64 string            `json:"body_b64"`
}

type response struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	BodyB64 string            `json:"body_b64"`
}

var mux = newMux()

func main() {}

//go:wasmexport manifest
func manifest() int32 {
	return serve(request{Method: "GET", Op: "manifest"})
}

//go:wasmexport handle
func handle() int32 {
	var in request
	if err := json.Unmarshal(pdk.Input(), &in); err != nil {
		pdk.SetErrorString("bad request: " + err.Error())
		return 1
	}
	return serve(in)
}

func serve(in request) int32 {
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
		pdk.SetErrorString(err.Error())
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
	w := &recorder{h: http.Header{}, status: 200}
	mux.ServeHTTP(w, r)
	out := response{Status: w.status, Headers: map[string]string{}, BodyB64: base64.StdEncoding.EncodeToString(w.b.Bytes())}
	for k := range w.h {
		out.Headers[k] = w.h.Get(k)
	}
	b, _ := json.Marshal(out)
	pdk.Output(b)
	return 0
}

// recorder is the http.ResponseWriter handle gives the plugin's handlers.
type recorder struct {
	h      http.Header
	b      bytes.Buffer
	status int
}

func (w *recorder) Header() http.Header         { return w.h }
func (w *recorder) Write(p []byte) (int, error) { return w.b.Write(p) }
func (w *recorder) WriteHeader(code int)        { w.status = code }
