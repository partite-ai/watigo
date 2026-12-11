package rt

var procIsProcessorFeaturePresent = kernel32.NewProc("IsProcessorFeaturePresent")

// winnt.h
const (
	_PF_ARM_V81_ATOMIC_INSTRUCTIONS_AVAILABLE = 34 // FEAT_LSE
	_PF_ARM_V82_DP_INSTRUCTIONS_AVAILABLE     = 43 // FEAT_DotProd
)

// cpuFeatures reports the CPU features wasmtime asks about, as the bitmask
// HostTable.cpu_features expects: lse, paca, fp16, dotprod, i8mm. Only those
// Windows reports in every version; the others are left out, so compiled
// code doesn't use them.
func cpuFeatures() uint64 {
	var f uint64
	for bit, pf := range map[uint]uintptr{0: _PF_ARM_V81_ATOMIC_INSTRUCTIONS_AVAILABLE, 3: _PF_ARM_V82_DP_INSTRUCTIONS_AVAILABLE} {
		if r, _, _ := procIsProcessorFeaturePresent.Call(pf); r != 0 {
			f |= 1 << bit
		}
	}
	return f
}
