//go:build amd64 && (darwin || linux || windows) && watigo_nocompiler

package rt

import _ "embed"

// The wasmtime runtime only, for x86_64 (blob/build-x86_64.sh).
//
//go:embed blob_amd64.so.gz
var blobImage []byte

const (
	HasCompiler = false
)
