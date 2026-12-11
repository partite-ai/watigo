# Compilation

watigo compiles wasm to native code with wasmtime's own compilers, which run
inside the native blob (see [runtime.md](runtime.md)). This document covers
the two builds (with and without the compiler), the two compilers, compiled
artifacts and what decides whether one loads, the compile cache, and
parallel compilation.

The API involved:

```go
// package watigo
const HasCompiler bool
const Target string // "aarch64-unknown-none" or "x86_64-unknown-none"
var ErrNoCompiler error

func NewEngine(opts ...EngineOption) (*Engine, error)
func WithCompiler(c Compiler) EngineOption // Cranelift (default) or Winch
func WithBaselineCPU() EngineOption
func WithParallelCompilation(n int) EngineOption
func WithCache(c Cache) EngineOption

func (e *Engine) CompileModule(wasm []byte) (*Module, error)
func (e *Engine) Precompile(wasm []byte) ([]byte, error)
func (e *Engine) DeserializeModule(b []byte) (*Module, error)
func (e *Engine) ArtifactVersion() string

// package component
func Compile(e *watigo.Engine, wasm []byte) (*Component, error)
func Precompile(e *watigo.Engine, wasm []byte) ([]byte, error)
func Deserialize(e *watigo.Engine, b []byte) (*Component, error)

// package cache
type Dir string // a watigo.Cache in a directory
```

## Two builds: with and without the compiler

The default build embeds the compiler blob: the wasmtime runtime plus
Cranelift and Winch. `-tags watigo_nocompiler` embeds the runtime-only blob
instead, which runs precompiled code and nothing else. `watigo.HasCompiler`
reports which one a binary has.

Embedded sizes (the blobs are gzipped in the binary, `internal/rt/*.so.gz`,
and inflated once per process when the first engine is made):

| | arm64 | amd64 |
|---|---|---|
| Runtime only (`-tags watigo_nocompiler`) | 0.45 MB (0.91 MB inflated) | 0.47 MB (1.03 MB) |
| With the compiler (default) | 2.79 MB (6.30 MB) | 3.50 MB (9.73 MB) |

Inflating takes about 30 ms for the compiler blob and 5 ms for the
runtime-only one (Apple M4 Pro).

In a runtime-only build:

- `CompileModule`, `Precompile`, `component.Compile` and
  `component.Precompile` return `ErrNoCompiler`, unless the engine has a
  cache that holds the artifact (see [The compile cache](#the-compile-cache)).
- `DeserializeModule` and `component.Deserialize` work as in the default
  build.
- `NewEngine(WithCompiler(Winch))` fails with `ErrNoCompiler`.
- `WithParallelCompilation` has no effect, and `WithBaselineCPU` only
  selects the `ArtifactVersion` a cache is read under.

Both blobs of an architecture are built from the same sources and share a
build id, so an artifact the compiler build makes loads in the runtime-only
build. The usual way to use the runtime-only build is to precompile on a
machine with the compiler, for the baseline CPU so the artifact loads on
any host of the architecture, and ship the artifact:

```go
// Build step, in a binary built without -tags watigo_nocompiler.
e, err := watigo.NewEngine(watigo.WithBaselineCPU())
if err != nil {
	return err
}
defer e.Close()
art, err := component.Precompile(e, wasm)
if err != nil {
	return err
}
err = os.WriteFile("app.cwasm", art, 0o644)
```

```go
// At run time, in a binary built with -tags watigo_nocompiler.
e, err := watigo.NewEngine()
if err != nil {
	return err
}
c, err := component.Deserialize(e, art)
```

The artifact must come from a build of the same watigo sources and the same
architecture (see [Artifacts](#artifacts)).

## Compilers: Cranelift and Winch

Cranelift, wasmtime's optimizing compiler, is the default.
`WithCompiler(Winch)` makes an engine compile with Winch, wasmtime's
baseline compiler, which compiles in a single pass: much faster to compile,
to code that runs slower. Winch suits wasm that runs too briefly to repay
Cranelift's compile time, or that has to start before Cranelift could
compile it.

Compiling `spidermonkey.wasm` (a 5.4 MB core module) with `Precompile`,
best of three, Apple M4 Pro (darwin/arm64):

| | Compile, 1 thread | Compile, 10 threads | Artifact |
|---|---|---|---|
| Cranelift | 2.25 s | 0.39 s | 13.8 MB |
| Winch | 0.35 s | 0.11 s | 24.9 MB |

- **One compiler per engine.** wasmtime compiles everything for an engine
  with one compiler, and Winch's code has a calling convention of its own,
  so the choice is the engine's. A store holds one engine's code.
- **Separate artifacts.** A Winch engine's `ArtifactVersion` is the
  Cranelift one's with `-winch` appended. Each engine loads only its own
  compiler's artifacts, and a cache shared by both keeps them apart
  instead of replacing one's with the other's.
- **Unsupported proposals.** Winch compiles WebAssembly 2.0, exceptions,
  memory64 and multiple memories, but not Wasm GC, typed function
  references or relaxed SIMD. Compiling a module or component that uses
  them fails with wasmtime's error, which names the proposal (for example
  "the GC proposal is disabled"). Exceptions work: a Winch engine keeps
  wasmtime's GC heap, which they live on. Wasm compiled
  from GC languages (Kotlin, Dart, OCaml or Java targeting WasmGC) needs a
  Cranelift engine; C-family runtimes such as CPython and QuickJS don't use
  Wasm GC.
- **No fallback.** watigo doesn't fall back to Cranelift for wasm Winch
  can't compile. A fallback would need a second wasmtime engine, and code
  compiled by it couldn't be instantiated in, or linked with, the Winch
  engine's stores.
- **Requirements.** Winch needs the compiler build, and signal-based traps:
  in a process run with `WATIGO_SIGNAL_TRAPS=0` (see [traps.md](traps.md)),
  `NewEngine(WithCompiler(Winch))` fails.
- **x28 on arm64.** Winch's shadow stack pointer is moved from x28 to x27
  and x28 is never allocated (`blob/patches/winch-reserve-x28.patch`), as
  in Cranelift (`blob/patches/cranelift-reserve-x28.patch`). See
  [platforms.md](platforms.md).

## What every engine compiles with

The engine configuration that affects compiled code is fixed by the blob
(`wg_engine_new` in `blob/src/lib.rs`), not by `EngineOption`s: Cranelift at
wasmtime's default optimization level (`speed`), signal-based traps with a
4 GiB reservation and 32 MiB guard region per memory (or explicit bounds
checks under `WATIGO_SIGNAL_TRAPS=0`), epoch interruption, Wasm GC and
exceptions with the deferred reference counting collector, and no threads
or stack switching proposals. The options that change code are the
compiler (`WithCompiler`) and the CPU features (`WithBaselineCPU`), and both
are part of the artifact version. [core.md](core.md) lists the proposals
supported.

Code is compiled for the bare-metal triple `watigo.Target`
(`aarch64-unknown-none` or `x86_64-unknown-none`), not the host OS's: the
blob is the same on every OS of an architecture, so one artifact serves
darwin, linux and windows alike.

### CPU features

An engine compiles for the host's CPU: its code may use every optional
feature wasmtime knows of that the host has, such as LSE atomics on arm64
or AVX2 on amd64. `WithBaselineCPU()` makes it compile for the
architecture's baseline instead (ARMv8.0, or SSE2), so its artifacts load
on any host of the architecture; use it for artifacts precompiled to ship
elsewhere.

- The blob gives wasmtime an explicit target, and an explicit target turns
  off wasmtime's inference of host features. So `wg_engine_new` enables the
  Cranelift flag of each feature the host has (`FEATURE_FLAGS` in
  `blob/src/lib.rs`: 5 on arm64, 19 on amd64), the same pairs wasmtime
  checks an artifact's flags against when it loads one. How the host's
  features are detected is in [platforms.md](platforms.md).
- An artifact loads on a host that has every feature it was compiled with,
  so either kind of engine loads baseline artifacts.
- The repository's test artifacts are baseline, so they load on every
  machine of their architecture.

## Artifacts

`Precompile` and `component.Precompile` return an artifact: wasmtime's
serialized form of the compiled code, an ELF image. `DeserializeModule` and
`component.Deserialize` load one. Loading is fast: the 13.8 MB
`spidermonkey.wasm` artifact above loads in about 2 ms.

**Artifacts are native code.** Loading one maps its code executable.
wasmtime checks that an artifact is compatible with the engine (its format,
version and compiler flags), not that its code is safe: only load artifacts
you made or otherwise trust, and keep them where nobody else can write.

### What loads where

An artifact loads in an engine when all of these match:

- **The build id.** `blob/build_id.rs` hashes everything the blob is built
  from: its Rust sources, `blob/std`, the vendored and patched wasmtime and
  Cranelift crates (`blob/vendor`), `blob/patches`, `Cargo.toml`,
  `Cargo.lock`, `.cargo/config.toml`, the Rust toolchain, the target spec
  and the export list.
  The result, `watigo-` and 32 hex digits, is set as wasmtime's module
  version (`ModuleVersionStrategy::Custom`), which wasmtime checks on load.
  wasmtime's own version, `51.0.1`, isn't enough: watigo's patches change
  what is compiled without changing it, so an artifact of a differently
  patched build would load. Any change to the blob's inputs changes the id.
- **The architecture.** The target triple is in the artifact.
- **The CPU features**, as above.
- **The compiler**: Cranelift's artifacts load only in Cranelift engines,
  Winch's only in Winch engines.
- **The trap mode.** Artifacts compiled for signal-based traps assume guard
  regions; those compiled under `WATIGO_SIGNAL_TRAPS=0` check bounds. Each
  loads only in the matching mode.

The OS doesn't matter, and neither does `WithParallelCompilation`: an
artifact is byte for byte the same with any number of threads.

The in-process compiler's output is also byte for byte the same as stock
wasmtime 51.0.1's, built with the same patched Cranelift and configuration
(`tools/refcompile`), which `TestPrecompileMatchesNative` checks.

### `ArtifactVersion`

`Engine.ArtifactVersion()` names the artifacts an engine makes and loads:
32 hex digits, the first half of a SHA-256 of the build id, the target, the
CPU features the engine's code may use (the host's, or none for a baseline
engine) and the trap mode, with `-winch` appended for a Winch engine. It is
the version a `Cache` saves artifacts under: a cache shared by different
machines keeps their host-compiled artifacts apart, and their baseline ones
together.

wasmtime has a `precompile_compatibility_hash` for this, but only builds
with the compiler have it, and the runtime-only build needs the same
version to read a cache. watigo computes its own in Go; the parts of the
engine configuration that hash also covers are fixed by the blob's
sources, so the build id covers them.

## The compile cache

```go
type Cache interface {
	// Get appends the artifact saved under version and key to dst and
	// returns the result, and whether there is one.
	Get(dst []byte, version, key string) ([]byte, bool)
	// Put saves artifact under version and key. Best-effort.
	Put(version, key string, artifact []byte)
}

func WithCache(c Cache) EngineOption
```

With a cache, `CompileModule`, `Precompile`, `component.Compile` and
`component.Precompile` look in the cache first and save there what they
compile. A later process with the same cache loads in milliseconds what
took seconds to compile. Package `cache` has a `Cache` in a directory:

```go
base, err := os.UserCacheDir()
if err != nil {
	return err
}
e, err := watigo.NewEngine(watigo.WithCache(cache.Dir(filepath.Join(base, "myapp"))))
```

How the engine uses it:

- **Keys.** An artifact is saved under the engine's `ArtifactVersion` and
  the key `module-<sha256 of the wasm>` or `component-<sha256>`. Both are
  lower-case letters, digits and `-`, so they can be file names.
- **A hit loads; a bad entry is replaced.** `CompileModule` and
  `component.Compile` load a cached artifact; if it doesn't load, they
  compile again and `Put` the new artifact over it. `Precompile` and
  `component.Precompile` don't load what they return, so they check the
  entry's ELF header instead (wasmtime's `Engine::detect_precompiled`): a
  truncated or foreign entry, or a module's artifact found under a
  component's key, is compiled again. An entry with a valid header but
  bad contents is returned as it is.
- **A miss compiles through an artifact.** With a cache, `CompileModule`
  and `component.Compile` precompile, save a copy, and load the artifact,
  rather than compiling straight to a loaded module.
- **Without the compiler**, a hit loads as usual and a miss returns
  `ErrNoCompiler`.
- **One compile per wasm per engine.** Concurrent calls for the same wasm,
  in one engine, compile it once: the others wait and then find it in the
  cache. Engines and processes don't coordinate; if two compile the same
  wasm at once, both `Put` it.
- **No shared memory.** `Get` appends to the caller's slice (the engine
  passes nil), so what it returns isn't the cache's, and `Put` is given a
  copy, which the cache keeps. A caller that changes what `Precompile`
  returned can't change what the cache holds.
- **No errors.** `Cache` has no error results: a failed `Get` is a miss,
  and a failed `Put` only means the next process compiles again.
- **Whole compiles only.** A component's embedded core modules compile
  with it, into one artifact. To cache or share a core module on its own,
  compile it separately and give it to the component's linker with
  `Linker.DefineModule` (see [component.md](component.md)).

A `Cache`'s methods may be called concurrently, and what it holds is loaded
as native code: a `Cache` must be trusted.

### `cache.Dir`

`cache.Dir` keeps each version's artifacts in a subdirectory named by the
version, one file per key: `<dir>/<version>/<key>.cwasm`.

- **Writes are atomic.** `Put` writes a temporary file (`.tmp-*`) in the
  version's directory, syncs it, and renames it into place, so processes
  may share the directory and a crash never leaves a partial artifact under
  an artifact's name. `Put` removes temporary files more than an hour old,
  which crashed writers left.
- **Names are checked.** A version or key that isn't lower-case letters,
  digits and `-` is neither read nor written, so no name reaches outside
  the directory.
- **Nothing is evicted.** Artifacts of old versions stay until removed.
  Each version is one directory, so an old one can be removed whole, for
  example every version directory other than the current engines'
  `ArtifactVersion`.
- **The directory must be the user's own.** It must be one only the user
  running the program can write, such as one under `os.UserCacheDir`, and
  never a shared one such as a directory in `os.TempDir`, where another
  user could create it first and fill it. This is documented, not checked,
  as with Go's build cache: `Cache` has no errors to report a failed check
  with, so a check could only stop caching silently.

### Why not wasmtime's cache

wasmtime has its own compile cache (its `cache` feature). It needs `std`, a
filesystem and a worker thread, none of which the blob has. A `Cache` is
two methods over opaque bytes, so it can be a directory, a shared store or
anything else, and the blob never touches the filesystem.

## Parallel compilation

`WithParallelCompilation(n)` makes an engine compile a module's or
component's functions on up to n threads at once; n <= 0 means
`GOMAXPROCS`. Without it, an engine compiles on one thread, the caller's.
It applies to Cranelift and Winch.

Compiling `spidermonkey.wasm` with Cranelift, Apple M4 Pro (10 performance
cores):

| Threads | 1 | 4 | 10 |
|---|---|---|---|
| Time | 2.25 s | 0.64 s (3.5x) | 0.39 s (5.8x) |

How it works:

- wasmtime runs compilation's parallel loops (validating function bodies,
  compiling functions and trampolines) through rayon, which needs `std`
  threads. A patch (`blob/patches/wasmtime-51-custom-parallel.patch`, a
  `custom-parallel` feature) runs them through `wasmtime_parallel_run`,
  which the embedder provides.
- The blob's `wasmtime_parallel_run` (`blob/src/parallel.rs`) reads the
  worker count from the calling native stack's header, where Go writes it
  around compile calls (wasmtime's engine has no place for it). With one
  worker, or a loop of one job, it runs the loop itself. Otherwise it exits
  to Go, which calls `wg_parallel_work` on n native stacks at once: the
  caller's, nested in its suspended call, and n-1 from the pool, each on
  its own goroutine. Each takes jobs from an atomic counter until none are
  left, so a loop costs one native call per thread, not one per function.
- If no memory can be had for another native stack, the other threads do
  its share. A panic in a worker is raised on the calling goroutine after
  every worker has returned.
- wasmtime collects the results in order, so the artifact is the same with
  any number of threads (`TestParallelCompilation`,
  `TestParallelArtifacts`), and the cache is unaffected.

It is opt-in because it costs memory while compiling (each thread holds one
function's compiler state) and up to n-1 more pooled native stacks, and
small modules gain nothing from it.

Compiling threads share the blob's allocator. Small allocations go through
a cache of free chunks per native stack, and the allocator's lock spins
briefly and then parks the waiting thread in Go, so that several parallel
compiles at once, with more threads than cores, don't spend their time
spinning. See [runtime.md](runtime.md).

## Why the compiler isn't translated to Go

Cranelift could be compiled to wasm and translated to Go source, making the
compiler pure Go. It isn't, because the generated package is very large: it
would add tens of megabytes to binaries, need gigabytes of memory for a
clean build, and compile wasm several times slower than native Cranelift.
