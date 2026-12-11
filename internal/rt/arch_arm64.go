//go:build arm64 && (darwin || linux || windows)

package rt

import "debug/elf"

const (
	// NativeTarget is the triple code is compiled for: bare metal, since
	// compiled wasm only ever calls into the blob, so one artifact serves
	// every OS.
	NativeTarget = "aarch64-unknown-none"

	elfMachine    = elf.EM_AARCH64
	relocRelative = uint32(elf.R_AARCH64_RELATIVE)

	// ArtifactSuffix distinguishes testdata artifacts per architecture.
	ArtifactSuffix = ""
)

// cacheSync cleans the data cache and invalidates the instruction cache over
// [start, end) (asm_arm64.s).
func cacheSync(start, end uintptr)

// Cache line sizes cacheSync steps by. 64 bytes is the smallest line on
// Apple's cores (where user code can't read CTR_EL0); linux reads the real
// values (icache_linux_arm64.go).
var dcacheLine, icacheLine uintptr = 64, 64
