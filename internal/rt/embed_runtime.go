//go:build arm64 && (darwin || linux || windows) && watigo_nocompiler

package rt

import _ "embed"

// The wasmtime runtime only: runs precompiled code.
//
//go:embed blob_arm64.so.gz
var blobImage []byte

const HasCompiler = false
