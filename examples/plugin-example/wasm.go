//go:build wasip1

// The same plugin as a WebAssembly module, run inside marquee-server.
// Build: GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o example.wasm ./examples/plugin-example
package main

import "github.com/bchoor/marquee-server/sdk/plugin"

var mux = newMux()

func main() {}

//go:wasmexport manifest
func manifest() int32 { return plugin.Manifest(mux) }

//go:wasmexport handle
func handle() int32 { return plugin.Handle(mux) }
