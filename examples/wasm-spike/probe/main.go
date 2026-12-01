//go:build wasip1

// Command probe is a throwaway WebAssembly plugin for the WASM spike: it
// allocates memory, spins forever and calls the host's mq_http, so the host's
// limits can be checked. Build:
// GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o probe.wasm ./examples/wasm-spike/probe
package main

import (
	"strconv"

	"github.com/extism/go-pdk"
)

//go:wasmimport extism:host/user mq_http
func mqHTTP(offset uint64) uint64

func main() {}

var keep [][]byte

//go:wasmexport alloc
func alloc() int32 {
	mb, _ := strconv.Atoi(pdk.InputString())
	for i := 0; i < mb; i++ {
		b := make([]byte, 1<<20)
		for j := range b {
			b[j] = 1
		}
		keep = append(keep, b)
	}
	pdk.OutputString("allocated " + strconv.Itoa(mb) + " MB")
	return 0
}

//go:wasmexport spin
func spin() int32 {
	n := 0
	for {
		n++
	}
}

//go:wasmexport http_probe
func httpProbe() int32 {
	in := pdk.AllocateBytes(pdk.Input())
	out := pdk.FindMemory(mqHTTP(in.Offset()))
	pdk.Output(out.ReadBytes())
	return 0
}
