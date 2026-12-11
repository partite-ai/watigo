//go:build amd64 && (darwin || linux || windows)

package rt

func cpuid(eaxArg, ecxArg uint32) (eax, ebx, ecx, edx uint32)
func xgetbv0() uint32

// x86Features are the features wasmtime asks about, as bits of
// HostTable.cpu_features. Keep in sync with X86_FEATURES in blob/src/lib.rs.
var x86Features = [...]string{
	"sse3", "ssse3", "sse4.1", "sse4.2", "popcnt", "avx", "avx2", "fma", "bmi1", "bmi2",
	"lzcnt", "cmpxchg16b", "avxvnni", "avx512bitalg", "avx512dq", "avx512f", "avx512vl",
	"avx512vbmi", "avx512vnni",
}

// cpuFeatures detects x86Features with CPUID, like Rust's std_detect: AVX and
// AVX-512 also need the OS to save their register state (XCR0).
func cpuFeatures() uint64 {
	bit := func(r uint32, n uint) bool { return r>>n&1 != 0 }
	maxLeaf, _, _, _ := cpuid(0, 0)
	_, _, c1, _ := cpuid(1, 0)
	var b7, c7, a71 uint32
	if maxLeaf >= 7 {
		_, b7, c7, _ = cpuid(7, 0)
		a71, _, _, _ = cpuid(7, 1)
	}
	var cExt uint32
	if maxExt, _, _, _ := cpuid(0x80000000, 0); maxExt >= 0x80000001 {
		_, _, cExt, _ = cpuid(0x80000001, 0)
	}
	var xcr0 uint32
	if bit(c1, 27) { // OSXSAVE
		xcr0 = xgetbv0()
	}
	avxOS := xcr0&0x6 == 0x6      // XMM, YMM
	avx512OS := xcr0&0xe6 == 0xe6 // and opmask, ZMM
	has := map[string]bool{
		"sse3":         bit(c1, 0),
		"ssse3":        bit(c1, 9),
		"sse4.1":       bit(c1, 19),
		"sse4.2":       bit(c1, 20),
		"popcnt":       bit(c1, 23),
		"cmpxchg16b":   bit(c1, 13),
		"avx":          bit(c1, 28) && avxOS,
		"fma":          bit(c1, 12) && avxOS,
		"avx2":         bit(b7, 5) && avxOS,
		"avxvnni":      bit(a71, 4) && avxOS,
		"bmi1":         bit(b7, 3),
		"bmi2":         bit(b7, 8),
		"lzcnt":        bit(cExt, 5),
		"avx512f":      bit(b7, 16) && avx512OS,
		"avx512dq":     bit(b7, 17) && avx512OS,
		"avx512vl":     bit(b7, 31) && avx512OS,
		"avx512vbmi":   bit(c7, 1) && avx512OS,
		"avx512vnni":   bit(c7, 11) && avx512OS,
		"avx512bitalg": bit(c7, 12) && avx512OS,
	}
	var f uint64
	for i, name := range x86Features {
		if has[name] {
			f |= 1 << i
		}
	}
	return f
}
