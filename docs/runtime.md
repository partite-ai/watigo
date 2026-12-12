# The runtime: wasmtime as a native blob, run from Go

watigo runs the real wasmtime runtime (wasmtime 51.0.1), not a port of it. wasmtime is built as a self-contained native code image, the *blob*, which is embedded in the Go binary. Go loads the image itself and calls into it, without cgo. This doc covers how that works: the blob, loading it, calls between Go and native code, the execution model, native stacks, and memory.

The Go side is `internal/rt`; the Rust side is `blob/`. Traps and signal handling are in [traps.md](traps.md), per-platform details in [platforms.md](platforms.md), the compilers and artifacts in [compilation.md](compilation.md). Building the blob and running the tests are in [development.md](development.md).

## The blob

The blob is wasmtime built as a `no_std` Rust crate (`blob/`) for a bare-metal target: `aarch64-unknown-none`, or for x86_64 a copy of `x86_64-unknown-none` with the hard-float System V ABI (`blob/targets/x86_64-unknown-none.json`), since Cranelift's code and wasmtime's float libcalls pass floats in SSE registers. It has no OS and no libc: it makes no system calls. What wasmtime needs from an OS, it gets through wasmtime's custom-platform APIs (`custom-virtual-memory`, `custom-sync-primitives`, `custom-native-signals`), which the blob implements by calling into Go (`blob/src/platform.rs`).

The crate is linked with `rust-lld` into a position-independent ELF shared object (`-shared -Bsymbolic -z defs`) that has no imports and only relative relocations. Its exports are the `wg_*` functions (`blob/exports.map`): a small C API over wasmtime's Rust API, for engines, modules, stores, instances, calls, the component model and the compiler.

There are four images, gzipped and embedded with `go:embed`:

| Build | arm64 | amd64 |
|---|---|---|
| Default: runtime, Cranelift and Winch | `blob_arm64_compiler.so.gz`: 2.8 MB (6.3 MB inflated) | `blob_amd64_compiler.so.gz`: 3.5 MB (9.7 MB) |
| `-tags watigo_nocompiler`: runtime only | `blob_arm64.so.gz`: 0.45 MB (0.9 MB) | `blob_amd64.so.gz`: 0.47 MB (1.0 MB) |

The runtime-only image runs precompiled artifacts and can't compile (see [compilation.md](compilation.md)). Both builds of one architecture come from the same sources and share a build id, so an artifact the default build makes, the runtime-only build loads.

How it's built (`blob/Cargo.toml`, `blob/.cargo/config.toml`, `blob/build.sh`):

- Release profile: `opt-level = 3`, LTO, one codegen unit, `panic = "abort"`, no unwind tables (nothing unwinds the blob's frames: panics abort, and wasmtime walks wasm stacks by frame pointer).
- `-Zbuild-std` rebuilds `core` and `alloc` with the blob's register settings, so no precompiled code in the image breaks them.
- On arm64: x18 is never used (`-Zfixed-x18`), nor is x28 (`+reserve-x28`); see [platforms.md](platforms.md). `build.sh` fails if the disassembly mentions either register, apart from the one function that reads the Windows TEB from x18.
- `-strict-align` is turned off: the bare-metal target assumes strict alignment, which user space on these OSes doesn't need.
- wasmtime, Cranelift and Winch are vendored with patches (`blob/patches/`): building the compiler without `std`, a raw component call API, parallel compilation through Go, no Pulley, and the x28 reservation. [development.md](development.md) covers them.

**Why not optimize for size.** `opt-level = "s"` or `"z"` would shrink the compiler image but make Cranelift and Winch compile noticeably slower; compile speed matters more than the last megabyte, and gzip already takes the image to about 40% of its size.

**Why not cgo.** Linking wasmtime's C API through cgo would need a C toolchain for every build and every cross-compilation target, and makes every call a cgo call. With the blob, a watigo program builds with `CGO_ENABLED=0` like any pure Go program, cross-compiles with `GOOS`/`GOARCH`, and controls the call path itself.

## Loading

`rt.Load` loads the blob once per process; `NewEngine` calls it. It:

1. Inflates the embedded image, checking the gzip checksum.
2. Maps memory for the image's whole span, and copies its `PT_LOAD` segments in. It refuses an image whose segment alignment is smaller than the host's page size: segments must not share a page, for W^X. (The image is linked with 64 KiB maximum page size.)
3. Applies the relocations, which must all be `R_AARCH64_RELATIVE` or `R_X86_64_RELATIVE`.
4. Sets each segment's protection (read, read+write or read+execute, never write+execute), flushes the instruction cache for code, and makes the `PT_GNU_RELRO` pages (vtables, function pointers, the GOT) read-only, as a dynamic loader does.
5. Looks up the exported symbols.
6. Calls `wg_init` with the host table: the page size, the host's CPU features ([platforms.md](platforms.md)), and the address of Go's exit entry.
7. Installs the signal or exception handlers ([traps.md](traps.md)).

On an Apple M4 Pro (darwin/arm64), `Load` takes about 30 ms with the compiler and 10 ms without, most of it inflating the image. If loading fails, including by a panic, the error is permanent for the process.

## Calls between Go and native code

### Native stacks

Native code (the blob, and the wasm code it runs) runs only on native stacks, and Go code only on goroutine stacks. An `rt.Thread` is a native stack: an 8 MiB mapping aligned to its size. Its lowest page holds a header, followed by an inaccessible guard page, and the stack itself grows down from the top toward the guard.

| Offset | What |
|---|---|
| 0 | the header's address (a main stack is its own header) |
| 8 | wasmtime's four TLS slots, then the blob's own slots: host-call parameter frames, the store context lent to the running host function, the compile worker count, the allocator's small-chunk cache |
| 128 | the call context, shared with Go's assembly (`callCtx`) |
| 512 | out-parameter slots, one per call depth (`Thread.Out`) |
| 1024 | names copied for lookups by name (`Thread.NativeStrs`) |
| `alignUp(16 KiB, page size)` | the guard page |

Because the stack is aligned to its size, native code finds the header by masking its stack pointer. That is how the blob implements thread-local storage: per native stack, not per OS thread. A goroutine may resume on a different OS thread after every call out to Go, but it always comes back to the same native stack.

### Entering native code and exits to Go

Go calls a blob function with `Thread.Call0` to `Call6`, by its number of word-sized arguments, and gets back one word. Out-parameters go through the header's slots. The stack switches are all in the blob (`blob/src/go.rs`), and the Go side is `internal/rt/asm_*.s`:

- **Entering.** `enterNative` saves the goroutine's SP, FP, LR and `g` in the call context and jumps (amd64) or calls (arm64) the blob's `wg_enter`. `wg_enter` switches to the native stack and calls the function with the C ABI. When the function returns, it switches back to the goroutine stack and returns to Go.
- **Exits.** When native code needs Go, it calls an exit stub, such as `watigo_exit_host_call`. The stub saves the native callee-saved registers on the native stack, switches to the goroutine stack and jumps to Go's `exitToGo`. That continues in `nativeExit`, an assembly function with a real frame that looks to Go as if the function that entered native code had called it. So Go can unwind, scan and move the goroutine stack while the exit runs. `nativeExit` calls `exitNative` (Go), which serves the exit. It then jumps to the blob's `wg_resume`, which switches back to the native stack and returns from the stub with the result.
- **Matched calls and returns.** Every call made in this scheme is matched by a return, so the CPU's return-address predictor stays in step.
- **No Go code on a native stack, ever.** Go's CPU profiler on Windows finds a thread's goroutine by its stack pointer; a sample taken while Go code ran on a native stack would find none and crash the runtime.

The exits are:

| Exit | What Go does |
|---|---|
| `host_call` | runs a core or component host function, or a Go resource's destructor |
| `vm` | reserves, commits, protects, resets or frees virtual memory for wasmtime |
| `mmap`, `munmap` | maps or frees memory for the blob's allocator |
| `publish`, `unpublish` | makes compiled code read+execute (flushing the instruction cache), or writable again |
| `wait`, `wake` | parks a thread on, or wakes one from, a contended blob lock (`park.go`) |
| `parallel` | runs a parallel compile loop on several native stacks ([compilation.md](compilation.md)) |
| `abort` | ends the process: a blob panic |

Measured on an Apple M4 Pro (darwin/arm64, Go 1.27.1):

| Benchmark | Time |
|---|---|
| Go → native → Go, calling a function that does nothing (`internal/rt` `BenchmarkTransition`) | 15 ns |
| Calling wasm `add(1, 2)` through `Func.Call` (`BenchmarkCallAdd`) | 33 ns |
| Go → wasm → Go host function → back (`BenchmarkCallHostRoundTrip`) | 65 ns |
| 1000 host function calls from one wasm call (`BenchmarkHostCallbacks1000`) | 28 µs (28 ns each) |

## The execution model: syscall mode

A call into native code runs on the calling goroutine's OS thread, in syscall mode: `enterNativeSyscall` calls `runtime.entersyscall` before entering, and `runtime.exitsyscall` once the function returns (`internal/rt/syscall_mode.go`). Each exit leaves syscall mode while Go serves it, and enters it again before going back into native code. The two functions are reached by `go:linkname`; they are on the runtime's list of linknamed symbols it keeps stable (go.dev/issue/67401). To the Go runtime, a goroutine running wasm is a goroutine in a long system call.

What follows from that:

- **A call into wasm doesn't return to Go until wasm returns, or calls a host function** (or the blob needs another exit). Go can't preempt native code, and watigo doesn't make wasm yield. A goroutine running wasm stays in it.
- **The GC doesn't wait for wasm.** A stop-the-world treats goroutines in syscalls as stopped, and their stacks hold only Go frames. In `TestDeadlineInterruptsAndGCLatency`, `runtime.GC()` takes well under a millisecond while another goroutine's wasm spins in an infinite loop.
- **Other goroutines keep running.** The runtime hands the P of a thread that stays in a syscall to another thread. So threads running wasm are not counted against `GOMAXPROCS`: n goroutines calling long-running wasm keep n OS threads busy. Bound the concurrency yourself if that matters.
- **Cancellation is by epochs.** Every call takes a context; when it ends, watigo sets the store's interrupt flag and advances the engine's epoch. Compiled code checks the epoch at function entries and loop back-edges. A store's epoch deadline is always one epoch ahead, so each advance runs the store's callback, which traps (`TrapInterrupt`) if the store's flag is set and otherwise moves the deadline on. Only a cancellation advances the epoch, so other stores of the engine pay one callback and continue. The API is in [core.md](core.md).
- **Tracebacks, profiles and the execution tracer see the goroutine at its syscall frame.** `entersyscall` records its caller's frame, and the runtime reads that frame in the GC's stack scan, in tracebacks (`runtime.Stack`, goroutine profiles) and in the execution tracer. After an exit, the recorded frame is `exitNative`'s, which has returned but is intact: nothing writes to the goroutine stack while native code runs, and the next exit writes the same values there. `exits_test.go` checks each of these readers on goroutines caught in native code after an exit, while exits nest and move the goroutine stack.
- **Signals still arrive.** SIGURG (preemption requests) and SIGPROF can interrupt a thread running wasm. Go's handlers deal with them as with any thread in a syscall: the goroutine isn't preempted, and a profile sample lands outside Go code. On linux/arm64 that relies on x28 ([platforms.md](platforms.md)).
- **Nothing between `entersyscall` and `exitsyscall` may grow the stack:** the functions on that path are `//go:nosplit`.

### Why calls don't yield to Go mid-wasm

Each of these would let Go regain control of a thread running wasm. None is used:

- **Running wasm outside syscall mode.** A goroutine running native code that never comes back to Go blocks a stop-the-world forever, and holds its P. The goroutine stack can't hold native frames either: stack copying can't fix their pointers into it, and Go's unwinders can't pass JIT frames.
- **wasmtime's async mode with fuel or epoch yields.** Every call would go through wasmtime's async entry and exit, which costs several times a whole synchronous call, and fuel counting adds a cost to every loop iteration and call in compiled code.
- **Polling the goroutine's `stackguard0`** (where Go asks a goroutine to yield) from compiled code: it is runtime-internal, and adds a check to loops and calls.
- **A watchdog thread** that interrupts wasm: an extra thread, and it still needs a way to make wasm stop.
- **Preempting with SIGURG** in a handler of watigo's own: it would have to chain Go's handler and depend on Go's private preemption protocol, and does nothing under `GODEBUG=asyncpreemptoff=1`.

## Threads and stores

Native stacks come from a pool (`AcquireThread`, `ReleaseThread`). The pool never shrinks: a stack is unmapped only after a call on it was abandoned (below).

- **A store keeps one native stack, from its first call until `Close`.** Every call into the store runs on it, from whichever goroutine makes the call. Different stores run on different stacks, and so in parallel; a store itself is for one goroutine at a time.
- **Engine-level work** (making an engine, compiling, advancing the epoch for a cancellation) borrows a stack from the pool for the duration.
- **Cost.** Each stack is 8 MiB of memory in a 16 MiB mapping (for the alignment). On darwin and linux only the pages touched cost memory; on Windows the 8 MiB is committed. Touched pages stay with the stack in the pool. So the memory held is set by the most stores ever open and used at once.
- **Nested calls.** A host function may call back into its store. The nested call runs on the same native stack, below the frames of the call it is nested in, and can nest again, up to 16 deep (`MaxDepth`; deeper calls into wasm fail with `ErrTooDeep`). wasm code's stack is limited by wasmtime's default, 512 KiB, counted from the outermost call into wasm on the stack, so nested calls share it; the rest of the 8 MiB is for the blob's own frames, the compiler's included.
- **Abandoned calls.** If a panic that isn't a host function's own, or a `runtime.Goexit` in a host function, unwinds Go out of an exit, the native frames of that call can never resume, and wasmtime's state in the store still refers to them. The thread is marked broken, every call it is nested in is abandoned too, and the store is closed once the outermost call has unwound. The broken stack is freed rather than pooled. (A host function's ordinary panic doesn't do this: it traps the guest, see [traps.md](traps.md).)
- **Blob panics end the process.** The blob is built with `panic = "abort"`, so nothing unwinds: a lock the panicking code held stays held, and whatever it was changing, in the store or in state all stores share (the allocator, the engine's registries), stays half changed. So the `abort` exit ends the process with an unrecoverable panic, `watigo: the wasmtime blob panicked: ...`. A guest can cause one only through a bug in wasmtime, Cranelift or watigo.
- **Locks.** wasmtime's own locks (`custom-sync-primitives`) are spin locks: wasmtime holds them only briefly, and never across a call into wasm or Go. The blob's allocator lock spins for a while, then parks the thread in Go (`wait` and `wake` exits), where it blocks like any goroutine.

## Memory

### Native memory

All memory native code uses is mapped by Go directly from the OS (`mmap`, or `VirtualAlloc` on Windows), outside the Go heap. `runtime.MemStats` doesn't count it, and `GOMEMLIMIT` doesn't limit it: a store's `Limits` do ([core.md](core.md)).

- **The blob's heap** is dlmalloc over segments of at least 4 MiB that Go maps. An allocation of 1 MiB or more gets a mapping of its own, unmapped when it's freed, and dlmalloc gives free segments back. Small allocations (up to 1 KiB) go through a cache of free chunks per native stack, so parallel compilation doesn't queue on the allocator's lock.
- **Compiled code** is published by the `publish` exit: made read+execute, never writable and executable at once, with the instruction cache flushed. The blob also records each published range in a lock-free table that its signal handler reads ([traps.md](traps.md)).

### Linear memories and GC heaps

Each linear memory, and each GC heap, reserves 4 GiB of address space when it's made: all a 32-bit memory can address. Growing makes more of the reservation accessible (the `vm` exit). A memory never moves, growing never copies, and compiled code can keep its base in a register (`memory_may_move(false)`, `memory_reservation_for_growth(0)`).

- A reservation costs address space, and memory only for the pages touched. Fresh pages are zero, so making a memory doesn't clear it.
- Memories are initialized by copying: each memory's data segments are merged into one image when the module is compiled (`memory_init_cow(true)`), and instantiation copies that image in. Nothing is mapped copy-on-write: the platform hooks report no image support, so wasmtime falls back to copying. (Without the merge, each data segment would get its own call in a compiled startup function; for a Go module's 100,000 segments that function takes Cranelift tens of seconds to compile.)
- With signals-based traps, a 32 MiB guard region follows the reservation, and accesses to 32-bit memories need no bounds checks ([traps.md](traps.md)).
- A 64-bit memory has the same 4 GiB reservation, so it can't grow past 4 GiB, and its accesses are bounds-checked.
- Each memory's reservation counts against the process's address space whatever its size; `Limits.Memories` caps how many a store can make ([core.md](core.md)).
- `Memory.Data` returns a slice of native memory. Its base stays valid while the store is open, but its length is the memory's size when `Data` was called: call `Data` again after the memory grows. After `Store.Close` the memory is unmapped, and the slice must not be used at all.

### Go memory and native code

watigo follows cgo's pointer rules, though it doesn't use cgo: Go memory passed to native code stays put and alive while native code may use it, and native memory holds Go pointers only to objects that are kept alive and don't move. This matters more than it does for cgo, because a call into the blob is suspended, not finished, while an exit runs Go code: on the same goroutine, whose stack can grow and move, while native code still holds what it was given.

- **Arguments.** `Thread.Call0` to `Call6` are `//go:uintptrescapes`, as cgo's calls and `syscall.LazyProc.Call` are: what `uintptr(unsafe.Pointer(p))`, written in an argument list, points to goes on the heap and stays alive until the call returns. Arguments that are plain integers cost nothing: the calls have fixed arities, so there's no variadic slice to escape. The pragma keeps them from being inlined, which costs 0.3 ns a call; a second set of inlinable calls that take no Go memory was left out, as not worth a second rule.
- **Native memory for anything native code holds across an exit:** the out-parameter slots and lookup names (the native stack's header page), each store's interrupt flag (allocated by the blob), core call buffers and component tapes (`rt.Tape`, freed with the store).
- **Pinned:** each `rt.Thread`, whose address its call context holds, for the life of its native stack.
- **Tape pointers.** Strings and lists passed to a component are read by native code where they are, not copied first; the tape that points to them is native memory. `tapeRefs` holds them until the call returns. Built with Go up to 1.27, it keeps them alive (`component/taperefs_nomove.go`): those releases never move heap objects. Built with Go 1.28 or later, or with `-tags watigo_pin`, it pins them with a `runtime.Pinner` (`taperefs_pin.go`).
- **Native addresses** become Go pointers only through `rt.NativePtr`, which is for native memory alone.

`TestGoPointersReachNativeCodeSafely` (`pointers_test.go`) allows `uintptr(unsafe.Pointer(...))` only in such argument lists and in the few functions that convert native memory. The suite also passes under `GOEXPERIMENT=cgocheck2`, which checks every store of a Go pointer into non-Go memory, and with `-tags watigo_pin`; [development.md](development.md) has the commands.
