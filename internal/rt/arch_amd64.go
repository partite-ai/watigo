//go:build amd64 && (darwin || linux || windows)

package rt

import "debug/elf"

const (
	NativeTarget = "x86_64-unknown-none" // see arch_arm64.go

	elfMachine    = elf.EM_X86_64
	relocRelative = uint32(elf.R_X86_64_RELATIVE)

	ArtifactSuffix = ".x86_64"
)

// flushICache makes code written to [start, end) executable (asm_amd64.s):
// nothing to do, as x86 keeps instruction fetch coherent with stores.
func flushICache(start, end uintptr)
