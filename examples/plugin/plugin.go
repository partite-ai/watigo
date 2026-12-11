// Package plugin holds the component the component examples run: world
// example:plugin/plugin (wit/plugin.wit), written in Rust (guest/), and the
// Go bindings cmd/witgen generates for it (bindings/).
//
// To rebuild the component, run guest/build.sh; to regenerate the bindings,
// go generate.
package plugin

import _ "embed"

//go:generate rm -rf bindings
//go:generate go run ../../cmd/witgen -wit wit -out bindings -pkg github.com/partite-ai/watigo/examples/plugin/bindings

// Wasm is the component, in binary format.
//
//go:embed plugin.wasm
var Wasm []byte
