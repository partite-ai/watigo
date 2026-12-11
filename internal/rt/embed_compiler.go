//go:build arm64 && (darwin || linux || windows) && !watigo_nocompiler

package rt

import _ "embed"

// The wasmtime runtime plus Cranelift: can also compile wasm.
//
//go:embed blob_arm64_compiler.so.gz
var blobImage []byte

const HasCompiler = true
