// Command wasm-spike is a throwaway host for the WASM plugin spike. It loads
// the example plugin and the probe plugin with the Extism Go SDK (on wazero)
// and prints one line per check. Not part of the server.
//
//	go run ./examples/wasm-spike -example example.wasm -probe probe.wasm
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	extism "github.com/extism/go-sdk"
)

func main() {
	examplePath := flag.String("example", "example.wasm", "example plugin")
	probePath := flag.String("probe", "probe.wasm", "probe plugin")
	flag.Parse()
	ctx := context.Background()

	// 3. Load the example plugin, time compile + first call.
	t0 := time.Now()
	ex, err := extism.NewPlugin(ctx, extism.Manifest{Wasm: []extism.Wasm{extism.WasmFile{Path: *examplePath}}},
		extism.PluginConfig{EnableWasi: true}, nil)
	must(err)
	_, man, err := ex.Call("manifest", nil)
	must(err)
	fmt.Printf("cold_start_ms=%d\n", time.Since(t0).Milliseconds())
	fmt.Printf("manifest=%s\n", body(man))
	for _, c := range [][2]string{{"POST", "signin/start"}, {"POST", "signin/poll"}, {"POST", "signin/poll"}, {"GET", "catalog/rows"}} {
		op, path, _ := strings.Cut(c[1], "/")
		req, _ := json.Marshal(map[string]any{"method": c[0], "op": op, "path": path, "profile": "main"})
		_, out, err := ex.Call("handle", req)
		must(err)
		if c[1] == "catalog/rows" {
			fmt.Printf("catalog_rows=%s\n", body(out))
		}
	}

	// 4 and 5. Probe plugin: 64 MB cap (1024 pages of 64 KiB), 1 s call timeout,
	// mq_http allowlist.
	allowed := []string{"example.com"}
	mqHTTP := extism.NewHostFunctionWithStack("mq_http", func(ctx context.Context, p *extism.CurrentPlugin, stack []uint64) {
		raw, _ := p.ReadString(stack[0])
		res := "refused: host not in allowed_hosts"
		if u, err := url.Parse(raw); err == nil && slices.Contains(allowed, u.Hostname()) {
			c := http.Client{Timeout: 5 * time.Second}
			if r, err := c.Get(raw); err != nil {
				res = "allowed: request error"
			} else {
				r.Body.Close()
				res = fmt.Sprintf("allowed: status %d", r.StatusCode)
			}
		}
		off, _ := p.WriteString(res)
		stack[0] = off
	}, []extism.ValueType{extism.ValueTypePTR}, []extism.ValueType{extism.ValueTypePTR})

	probe := func(timeoutMs uint64) *extism.Plugin {
		p, err := extism.NewPlugin(ctx, extism.Manifest{
			Wasm:    []extism.Wasm{extism.WasmFile{Path: *probePath}},
			Memory:  &extism.ManifestMemory{MaxPages: 1024},
			Timeout: timeoutMs,
		}, extism.PluginConfig{EnableWasi: true}, []extism.HostFunction{mqHTTP})
		must(err)
		return p
	}
	for _, mb := range []string{"16", "100"} {
		_, out, err := probe(20000).Call("alloc", []byte(mb))
		fmt.Printf("alloc_%sMB out=%q err=%v\n", mb, out, short(err))
	}
	spinner := probe(1000)
	t1 := time.Now()
	_, _, err = spinner.Call("spin", nil)
	fmt.Printf("spin_stopped_after_ms=%d err=%v\n", time.Since(t1).Milliseconds(), short(err))
	for _, u := range []string{"https://example.com/", "https://evil.invalid/"} {
		_, out, err := probe(1000).Call("http_probe", []byte(u))
		fmt.Printf("http %s -> %s err=%v\n", u, out, short(err))
	}
}

func body(out []byte) string {
	var r struct {
		Status  int    `json:"status"`
		BodyB64 string `json:"body_b64"`
	}
	_ = json.Unmarshal(out, &r)
	b, _ := base64.StdEncoding.DecodeString(r.BodyB64)
	return strings.TrimSpace(string(b))
}

func short(err error) any {
	if err == nil {
		return nil
	}
	s := err.Error()
	if len(s) > 120 {
		s = s[:120]
	}
	return s
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
