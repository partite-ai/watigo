//go:build amd64 && (darwin || linux || windows) && !watigo_nocompiler

package rt

import _ "embed"

// The wasmtime runtime plus Cranelift, for x86_64 (blob/build-x86_64.sh compiler).
//
//go:embed blob_amd64_compiler.so.gz
var blobImage []byte

const (
	HasCompiler = true
)
