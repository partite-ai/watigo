//go:build arm64

package rt

import _ "unsafe" // for go:linkname

// getAuxv returns the auxiliary vector the kernel passed to the process. It is
// on the runtime's list of linknamed symbols it keeps stable for
// golang.org/x/sys/cpu ("do not remove or change the type signature",
// go.dev/issue/67401), and needs neither cgo nor /proc.
//
//go:linkname getAuxv runtime.getAuxv
func getAuxv() []uintptr

const (
	_AT_HWCAP  = 16
	_AT_HWCAP2 = 26

	// arch/arm64/include/uapi/asm/hwcap.h
	hwcapAtomics = 1 << 8  // FEAT_LSE
	hwcapFPHP    = 1 << 9  // FEAT_FP16, scalar
	hwcapASIMDHP = 1 << 10 // FEAT_FP16, vector
	hwcapASIMDDP = 1 << 20 // FEAT_DotProd
	hwcapPACA    = 1 << 30 // FEAT_PAuth, address key
	hwcap2I8MM   = 1 << 13 // FEAT_I8MM
)

// cpuFeatures reports the CPU features wasmtime asks about, as the bitmask
// HostTable.cpu_features expects: lse, paca, fp16, dotprod, i8mm. Same
// mapping as Rust's std_detect on linux/aarch64.
func cpuFeatures() uint64 {
	var hwcap, hwcap2 uintptr
	auxv := getAuxv()
	for i := 0; i+1 < len(auxv); i += 2 {
		switch auxv[i] {
		case _AT_HWCAP:
			hwcap = auxv[i+1]
		case _AT_HWCAP2:
			hwcap2 = auxv[i+1]
		}
	}
	return hwcapFeatures(hwcap, hwcap2)
}

func hwcapFeatures(hwcap, hwcap2 uintptr) uint64 {
	var f uint64
	set := func(bit uint, ok bool) {
		if ok {
			f |= 1 << bit
		}
	}
	set(0, hwcap&hwcapAtomics != 0)
	set(1, hwcap&hwcapPACA != 0)
	set(2, hwcap&(hwcapFPHP|hwcapASIMDHP) == hwcapFPHP|hwcapASIMDHP)
	set(3, hwcap&hwcapASIMDDP != 0)
	set(4, hwcap2&hwcap2I8MM != 0)
	return f
}
