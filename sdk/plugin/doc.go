// Package plugin is the Go kit for marquee-server WebAssembly plugins
// (docs/plugins.md, "WebAssembly plugins"). A plugin keeps its normal
// net/http handlers and declares two exports in its main package:
//
//	//go:wasmexport manifest
//	func manifest() int32 { return plugin.Manifest(mux) }
//
//	//go:wasmexport handle
//	func handle() int32 { return plugin.Handle(mux) }
//
// Outbound calls go through plugin.Transport (only to the manifest's
// allowed_hosts), state through plugin.KV*, secrets through plugin.Secret
// and logs through plugin.Log.
//
// Build with the standard toolchain:
//
//	GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o myplugin.wasm .
//
// Everything but this comment builds only for wasip1.
package plugin
