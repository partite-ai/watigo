//go:build arm64

package rt

import "syscall"

// cpuFeatures reports the CPU features wasmtime asks about, as the bitmask
// HostTable.cpu_features expects: lse, paca, fp16, dotprod, i8mm.
func cpuFeatures() uint64 {
	var f uint64
	for i, name := range []string{"FEAT_LSE", "FEAT_PAuth", "FEAT_FP16", "FEAT_DotProd", "FEAT_I8MM"} {
		if v, err := syscall.SysctlUint32("hw.optional.arm." + name); err == nil && v != 0 {
			f |= 1 << i
		}
	}
	return f
}
