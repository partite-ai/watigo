# Platforms

watigo runs on arm64 and amd64, on darwin, linux and windows: six `GOOS`/`GOARCH` pairs. Every Go file is built under `(arm64 || amd64) && (darwin || linux || windows)`, so on any other platform the packages don't build ("build constraints exclude all Go files"). It needs no cgo: `CGO_ENABLED=0` works everywhere, and so does building with cgo on.

This doc covers what differs between the platforms. How the blob is loaded and called is in [runtime.md](runtime.md), traps in [traps.md](traps.md). How to build the blob and run the tests on each platform is in [development.md](development.md).

## One artifact per architecture

wasm is compiled for a bare-metal target, `aarch64-unknown-none` or `x86_64-unknown-none` (`watigo.Target`), which is also what the blob itself is built for. Compiled wasm only ever calls into the blob, never into the OS, so the OS doesn't change the code: an artifact compiled on any OS loads on the others of the same architecture, given the same blob build, CPU features and trap mode ([compilation.md](compilation.md)).

## Architectures

| | arm64 | amd64 |
|---|---|---|
| Native calling convention | AAPCS64 | System V, on Windows too (the blob's handlers that Windows calls are `extern "win64"`) |
| Where Go keeps the current goroutine (`g`) | register x28 | thread-local storage (FS or GS); R14 is only a cache |
| Registers native code must not touch | x18 and x28 (below) | none |
| Instruction cache | flushed after publishing code (below) | coherent: nothing to do |
| The blob's `memcpy`/`memset` | its own (`blob/src/mem_aarch64.rs`) | `compiler_builtins`' |
| Embedded blob, default build / runtime only | 2.8 MB / 0.45 MB | 3.5 MB / 0.47 MB |
| Test artifacts | `name.cwasm` | `name.x86_64.cwasm` |

### x28 on arm64

On linux/arm64, Go's signal handler takes the current goroutine straight from x28 in a binary built without cgo: `runtime·sigtramp` calls `load_g` only when `iscgo` is set. A signal can arrive at any instruction of native code (SIGURG preemption requests, SIGPROF, or a signal another process sends), so x28 must hold the goroutine's `g` at every instruction of the blob and of compiled wasm. If it doesn't, Go's handler runs with a garbage `g` and the process dies without a traceback.

So nothing in native code writes x28:

- **The blob's own code** is built with `+reserve-x28`, with `core` and `alloc` rebuilt the same way (`-Zbuild-std`). `blob/build.sh` disassembles the image and fails if any instruction names x28.
- **Cranelift** is patched (`blob/patches/cranelift-reserve-x28.patch`, a few lines in `aarch64/abi.rs`): x28 isn't in the allocatable registers, and prologues never save or restore it, so it can't be restored to a stale value either.
- **Winch** is patched (`blob/patches/winch-reserve-x28.patch`): its shadow stack pointer moves from x28 to x27, and x28 is never allocated. Cranelift already treats x27 as clobbered by Winch callees.
- **The blob's stack switches** (`blob/src/go.rs`) don't save or restore x28 across exits, so it stays the goroutine's `g` throughout.
- **Wasm atomics stay unsupported.** Without LSE, Cranelift compiles atomic read-modify-write and compare-and-swap to loops that name x28. They come only from the threads proposal, which the blob's wasmtime is built without, so no module that uses atomics compiles; `TestRejectsAtomics` checks that. A `WithBaselineCPU` engine would emit those loops even on LSE hardware.

The reservation applies on every OS, since the same blob and artifacts run on all of them; only linux needs it. On darwin and windows, Go's handler loads `g` from thread-local storage. It costs Cranelift one of its allocatable registers.

x18 is the platform register on macOS and Windows: the OS may change it at any time. Cranelift never allocates it, and the blob is built with `-Zfixed-x18`. The one exception is the blob's function that reads the Windows TEB from x18 (`watigo_windows_teb`), which `build.sh`'s check allows.

amd64 needs no reservation. Go keeps `g` in thread-local storage, reloads R14 from it after every call to an ABI0 assembly function, and its signal handler reads it from there too. Native code never touches FS or GS, except to read the TEB at `gs:0x30` in the Windows exception handler.

## CPU features and `WithBaselineCPU`

An engine compiles for the host's CPU: its code may use every optional feature wasmtime knows of that the host has. The blob gives wasmtime an explicit target, which turns off wasmtime's own detection of host features, so Go detects them and passes them in the host table when the blob loads. `wg_engine_new` then enables the Cranelift flag for each feature the host has: the same flags wasmtime checks an artifact against when it loads it.

| Platform | Features wasmtime asks about | How Go detects them |
|---|---|---|
| amd64, every OS | SSE3, SSSE3, SSE4.1, SSE4.2, POPCNT, AVX, AVX2, FMA, BMI1, BMI2, LZCNT, CMPXCHG16B, AVX-VNNI, AVX-512 (F, DQ, VL, BITALG, VBMI, VNNI) | `CPUID`, and `XGETBV` for whether the OS saves AVX and AVX-512 register state (`cpu_amd64.go`), like Rust's `std_detect` |
| darwin/arm64 | LSE, PAuth, FP16, DotProd, I8MM | `sysctl hw.optional.arm.FEAT_*` (`cpu_darwin.go`) |
| linux/arm64 | the same | `AT_HWCAP` and `AT_HWCAP2` from the auxiliary vector, through `runtime.getAuxv` (`cpu_linux.go`); no `/proc`, no cgo |
| windows/arm64 | LSE and DotProd only | `IsProcessorFeaturePresent` (`cpu_windows_arm64.go`): the others aren't reported in every Windows version, so compiled code doesn't use them |

`WithBaselineCPU()` makes an engine compile for the architecture's baseline instead, ARMv8.0 or SSE2, so that its artifacts load on any host of the architecture: use it to precompile artifacts for other machines. An artifact loads where the host has every feature it was compiled with, so either kind of engine loads baseline artifacts. Without the compiler, the option only selects the `ArtifactVersion` a cache is read under.

`Engine.ArtifactVersion` hashes the features an engine's code may use: the host's, or none for a baseline engine. A cache shared by different machines keeps their host-compiled artifacts apart and their baseline artifacts together. The test artifacts are compiled for the baseline, so those generated on one machine load on every other. `TestHostCPUFeatures` checks that a host engine's artifacts differ from a baseline engine's, and that a host engine loads baseline artifacts.

## Operating systems

| | darwin | linux | windows |
|---|---|---|---|
| Native memory | `mmap`, `mprotect` | `mmap`, `mprotect` | `VirtualAlloc` (reserve, commit), `VirtualProtect` region by region, `VirtualFree` |
| A native stack's 8 MiB | backed when touched | backed when touched | committed up front (Windows charges commit whether or not it's touched) |
| Making a range zero pages again | cleared by hand (`madvise` doesn't promise zeros) | `madvise(MADV_DONTNEED)` | decommitted and committed again |
| Instruction cache (arm64) | `DC CVAU`/`IC IVAU` by 64-byte lines (the smallest on Apple cores; user code can't read `CTR_EL0` there) | the same, by the line sizes in `CTR_EL0` | `FlushInstructionCache` |
| Trap mechanism | signals, handler installed with libc's `sigaction` | signals, handler installed with `rt_sigaction` | vectored exception and continue handlers, and the TEB stack-bounds swap |
| Guard-page fault | SIGBUS | SIGSEGV | access violation |

The details of the trap mechanisms are in [traps.md](traps.md).

**Page sizes.** The host's page size comes from `syscall.Getpagesize`: 16 KiB on Apple arm64, 4 KiB on x86 and most Linux arm64 kernels, and 16 KiB or 64 KiB on some Linux arm64 kernels. The blob is linked with a 64 KiB maximum page size, so its segments never share a page on any of them; the loader refuses an image whose segment alignment is below the host's page size. The native stack's guard page is placed at the first page boundary at or past 16 KiB. With 64 KiB pages, the read-only-after-relocation region may cover no whole page, and stays writable.

## Go versions

The module needs Go 1.27 or later. Calls into the blob use `runtime.entersyscall` and `runtime.exitsyscall` (and on linux/arm64 `runtime.getAuxv`), linknamed: Go keeps them stable for that use ([runtime.md](runtime.md#the-execution-model-syscall-mode)). Built with Go 1.28 or later, component calls pin the Go memory they pass to native code rather than only keeping it alive, since those releases aren't yet checked to keep heap objects where they are ([runtime.md](runtime.md#go-memory-and-native-code)).

## What is tested where

The suite (with and without `-tags watigo_nocompiler`) runs on:

| Platform | Where |
|---|---|
| darwin/arm64 | natively, on an Apple M4 Pro |
| darwin/amd64 | on the same Mac, under Rosetta 2 |
| linux/arm64 | in a Linux VM on that Mac (Docker), 4 KiB pages |
| linux/amd64 | in the same VM, under Rosetta for Linux |
| windows/arm64 | in a Windows 11 on ARM VM |
| windows/amd64 | in the same VM, under Windows' x64 emulation |

On darwin it also runs under `GOEXPERIMENT=cgocheck2` and with `-tags watigo_pin` ([runtime.md](runtime.md#go-memory-and-native-code)).

Not covered:

- **Real x86 hardware.** amd64 runs only under emulation, so the feature detection has seen only the emulators' `CPUID`.
- **Linux arm64 kernels with 16 KiB or 64 KiB pages**, and Linux on bare metal: the code handles larger pages, but it has run only in a VM with 4 KiB pages.
- **`WATIGO_SIGNAL_TRAPS=0`.** The suite's precompiled test artifacts are compiled with signals-based traps and don't load in the explicit-checks mode, so most tests fail there; only tests that compile their own wasm exercise that mode.
- **The race detector on linux without cgo**: `-race` needs cgo on linux, and with cgo Go's signal handler loads `g` from thread-local storage, so a race run doesn't exercise the x28 path.
