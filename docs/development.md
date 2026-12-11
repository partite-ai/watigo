# Working on watigo

How the repository is laid out, how to rebuild what's generated in it (the
native blobs, the vendored wasmtime, bindings, test guests and test
artifacts), how to run the tests on every platform, and the benchmarks.

Everything generated is checked in: the blobs (`internal/rt/*.so.gz`), the
test components and their artifacts, and the generated bindings. Working on
the Go code needs only Go 1.27 or later; the Rust toolchains below are needed
only to rebuild those.

## Repository layout

| Path | What |
|---|---|
| `/` (package `watigo`) | Engines, stores, core modules, limits, locals, traps, the `Cache` interface |
| `component/`, `component/types` | The component model |
| `cache/` | `cache.Dir`, a `Cache` in a directory |
| `wasi/` | WASI 0.2 in Go; `wasi/wit` is the WIT it implements, `wasi/bindings` is generated from it |
| `cmd/witgen` | Go bindings from WIT |
| `internal/rt` | The Go side of the blob: loading, calls between Go and native code, signals, memory; the embedded blobs (`blob_{arm64,amd64}[_compiler].so.gz`) |
| `internal/testdata` | Test wasm: `.wat` sources and their `.wasm`, the test components, precompiled `.cwasm` artifacts, `generate.sh` |
| `internal/testenv` | Finding and loading test programs for tests of any package; `TestWriteArtifacts` |
| `internal/gentest` | witgen's bindings for the test components, and tests of them |
| `examples/` | Example programs; `examples/plugin` is the component they run, with its Rust source in `examples/plugin/guest` |
| `bench/` | Benchmarks against stock wasmtime: a separate Go module |
| `tools/` | Rust sources of the test components (`testcomp`, `rescomp`, `worldcomp`, `wasicomp`, `httpcomp`, `sockcomp`) and `refcompile` |
| `blob/` | The Rust crate built into the blob: `src/`, the stand-in `std` (`std/`), the wasmtime patches (`patches/`), and the build scripts |
| `docs/` | These documents |
| `.github/workflows` | CI (below) |

## Toolchains

- **Go 1.27** or later (`go.mod`).
- **For the blob:** Docker, for the checked-in blobs
  (`build-canonical.sh`, below). Native builds need rustup:
  `blob/rust-toolchain.toml` pins Rust `1.97.1` with the `rust-src`
  component (the blob rebuilds `core` and `alloc` with `-Zbuild-std`) and
  `llvm-tools` (`rust-objcopy` and `llvm-objdump`); the build scripts
  install it through rustup if it's missing, and link with its `rust-lld`.
  Any host rustup supports cross-compiles both architectures' blobs.
  `vendor.sh` needs `curl`, `patch`, and `sha256sum` or `shasum`.
- **For the test guests:** rustup's `stable` toolchain with the
  `wasm32-unknown-unknown` and `wasm32-wasip2` targets, and `wasm-tools`.
  The build scripts in `tools/` use the toolchain by path
  (`$HOME/.rustup/toolchains/stable-aarch64-apple-darwin`).

## The blob

The blob is wasmtime 51.0.1 (with Cranelift 0.138.1 and Winch in the
compiler build) built for a bare-metal target (`aarch64-unknown-none`, or
`x86_64-unknown-none`) and linked into a self-contained, position-independent
ELF shared object with no imports, which `internal/rt` loads and calls
without cgo. How it's loaded and run is in [runtime.md](runtime.md).

### Building

```sh
blob/build-canonical.sh         # all four, in the canonical container: the checked-in blobs,
                                # and THIRD_PARTY_LICENSES
```

Natively, for development:

```sh
blob/vendor.sh                  # after cloning, and after changing a patch
blob/build.sh                   # arm64, runtime only -> internal/rt/blob_arm64.so.gz
blob/build.sh compiler          # arm64, with the compiler -> internal/rt/blob_arm64_compiler.so.gz
blob/build-x86_64.sh            # amd64, runtime only -> internal/rt/blob_amd64.so.gz
blob/build-x86_64.sh compiler   # amd64, with the compiler -> internal/rt/blob_amd64_compiler.so.gz
```

`blob/vendor.sh` downloads the wasmtime and Cranelift crates the blob
builds against from crates.io, checks each against its SHA-256, applies
`blob/patches` in order, and puts the result in `blob/vendor`
(git-ignored). To change a patch, edit the crate in `blob/vendor`, then
regenerate the patch with `diff -ruN` against a fresh copy made by the
script.

Each build script:

1. Builds the crate (`blob/Cargo.toml`) as a static library with
   `cargo build --locked --release`, with `RUSTC_BOOTSTRAP=1` for the unstable flags
   it needs. The `compiler` argument turns on the crate's `compiler`
   feature: wasmtime's `cranelift`, `winch` and `custom-parallel`.
2. Links it with `rust-lld` into a shared object: `-Bsymbolic`,
   `--gc-sections`, `-z defs` (no undefined symbols: the blob imports
   nothing), 64 KiB maximum page size, and `exports.map`, which exports the
   `wg_*` functions and nothing else.
3. On arm64, fails if any instruction mentions x18 or x28, other than in
   `watigo_windows_teb` (which reads the TEB from x18 on Windows). Go's
   linux/arm64 signal handler reads the current goroutine from x28, and
   macOS and Windows may clobber x18. See [platforms.md](platforms.md).
4. Strips it, and gzips it (`gzip -9 -n`: no name or time in the header)
   into `internal/rt`.

It also lists the packages it compiled for the target, from cargo's JSON
messages, in `target/crates[_compiler].txt` (`target-x86/…` on amd64), for
the third-party notices (below).

It prints the sizes of the embedded, stripped and unstripped images. The
unstripped ones stay in `blob/target` (arm64) and `blob/target-x86`
(amd64), for disassembly.

Build settings, from `blob/Cargo.toml` and `blob/.cargo/config.toml`:

- The release profile: `opt-level = 3`, `lto = true`, `codegen-units = 1`,
  `panic = "abort"` (nothing unwinds the blob's frames; see
  [traps.md](traps.md)), `trim-paths = "all"` (panic messages name crates,
  not the build machine's paths).
- `-Z fixed-x18` and `+reserve-x28`: the compiler never allocates x18 or
  x28. `core` and `alloc` are rebuilt with them (`build-std`), since the
  precompiled ones aren't.
- `-strict-align`: the bare-metal target assumes strict alignment, which
  the blob, running in user space, doesn't need. Without it, LLVM copies
  small structs inline and doesn't split unaligned accesses into bytes:
  faster calls and a smaller blob.
- `-C force-unwind-tables=no`: no `.eh_frame`, since panics abort and
  wasmtime walks wasm stacks by frame pointer.
- On amd64, the built-in `x86_64-unknown-none` target is soft-float, but
  Cranelift's code and wasmtime's libcalls pass floats in SSE registers. So
  `build-x86_64.sh` builds for `blob/targets/x86_64-unknown-none.json`, a
  copy of it with the hard-float System V ABI that keeps the built-in name
  (so wasmtime sees the triple it compiles for as the host's), and the
  engine is told so with `Config::x86_float_abi_ok`.

### Reproducible builds

The checked-in blobs are built by `blob/build-canonical.sh`, in a pinned
linux/arm64 container, and any machine with Docker rebuilds them byte for
byte: from the same sources, it leaves `git status` clean. The container
is `rust:1.97.1-slim-trixie`, pinned by digest, with `rust-src`,
`llvm-tools`, `curl` and `patch` added. It cross-compiles both
architectures, as the native scripts do; on an x86 machine, Docker
emulates arm64, which works but is slow. Its build output and Cargo's
registry cache are kept in Docker volumes (`watigo-blob-*`), and
`blob/vendor` is recreated only when `vendor.sh` or a patch changes.

The image's security updates don't matter to the blobs: nothing from it
ends up in them, and every input of the build is pinned and checksummed.
A newer base image should build the same bytes; when it's bumped, rebuild
and check that `git status` stays clean.

What makes the bytes depend only on the sources:

- **One host triple.** Cargo hashes each crate's dependencies into its
  `-C metadata`, and so into its symbols, its `TypeId`s and the code's
  layout. Build scripts are compiled for the host, and cargo hashes the
  host triple into host crates, so every crate with a build script
  (`compiler_builtins`, much of wasmtime and Cranelift), and everything
  that depends on one, gets a different hash on another host triple. A
  native build on another host works and passes the tests, but its bytes
  differ; the container fixes the host as `aarch64-unknown-linux-gnu`.
- **The toolchain** is the one `rust-toolchain.toml` pins; `rust-lld`,
  `rust-objcopy` and `llvm-objdump` come from it, not from the host. The
  build scripts check that through `blob/env.sh`, which they source.
- **Paths.** The release profile's `trim-paths` keeps the build machine's
  paths out of panic messages: they name `vendor/…`, the registry's crates
  by name, and `/rustc/<commit>/…` for `core` and `alloc`. Cargo hashes
  workspace crates and the toolchain's library by relative paths, so the
  checkout's location doesn't matter.
- **Git.** cranelift-codegen's build script puts the `git rev-parse HEAD`
  of its directory into its version string. `blob/vendor` isn't a git
  repository, so git would find the enclosing checkout, and the compiler
  blobs would change with every commit: `env.sh` sets
  `GIT_CEILING_DIRECTORIES` to stop it at `vendor/`.
- **Dependencies** are `Cargo.lock`'s (`--locked`), and `vendor.sh` checks
  each vendored crate against its SHA-256.
- **Compression** is the container's gzip. (gzip implementations compress
  the same input to different bytes.)

### Third-party notices

The blobs are distributed in binary form, so the repository carries the
notices of every crate compiled into them: `THIRD_PARTY_LICENSES`.
`blob/third-party.sh` writes it from the lists the four builds leave in
`blob/target` and `blob/target-x86`, and `build-canonical.sh` runs it after
them, so the notices match the checked-in blobs:

- Each crate is listed with its version and license, marked "modified" if
  `blob/patches` patch it, with the license texts it ships (`LICENSE*`,
  `COPYING`, `COPYRIGHT`, `NOTICE`, `UNLICENSE`). Each distinct text is
  included once.
- `core`, `alloc` and `compiler_builtins` come from `rust-src`: they're
  listed with the toolchain's version. `compiler_builtins`'s texts are in
  its parent directory.
- A crate published without a license file falls back on its `license`
  field: `Apache-2.0 WITH LLVM-exception` is watigo's `LICENSE` (wasmtime's
  `LICENSE` file, byte for byte), and `MIT OR Apache-2.0` is used under
  Apache-2.0, that file's first part. Any other license with no file stops
  the script, for someone to decide.
- Build scripts and proc macros run on the build machine and aren't in the
  blobs, so they aren't listed.

### The build id

`blob/build_id.rs` hashes every input of the blob: `Cargo.toml`,
`Cargo.lock`, `.cargo/`, `build.rs`, `build_id.rs`, `exports.map`,
`patches/`, `rust-toolchain.toml`, `src/`, `std/`, `targets/` and
`vendor/`, skipping hidden files (`.DS_Store`, editor swap files, the
vendoring stamp). The blob tags the
artifacts it makes with it, and loads no others (see
[compilation.md](compilation.md)). So **any change under `blob/`, even to a
comment, invalidates every artifact**: after rebuilding the blobs,
regenerate the test artifacts (below), or the tests that load them fail.
The four blobs share the id.

### Size

The blobs are embedded gzipped, to about 40% of their size, and inflated
once per process when the first engine is made (about 30 ms for the
compiler blob). The current sizes are in
[compilation.md](compilation.md#two-builds-with-and-without-the-compiler).

The blob is built at Cargo's default release optimization level,
`opt-level = 3`. `opt-level = "s"` or `"z"` would shrink the compiler blob,
but they also make Cranelift itself slower, and so every compile of wasm.
Compile speed matters more than a megabyte of binary, and gzip gives the
largest saving for a one-time cost. The size savings that cost no speed
are taken: no Pulley (`wasmtime-51-no-pulley.patch`), no unwind tables, and
`-strict-align` off.

### The patches to wasmtime

`blob/vendor.sh` applies these, in this order, to the crates.io sources of
wasmtime 51.0.1, wasmtime-environ, wasmtime-internal-cranelift,
wasmtime-internal-winch, winch-codegen and cranelift-codegen, -bforest,
-entity and -native 0.138.1. The runtime alone builds `no_std` upstream;
the compiler doesn't.

- **`wasmtime-51-no-std-compiler.patch`**: builds the compile pipeline
  (wasmtime's `cranelift` and `winch` features, wasmtime-environ's
  compilation, Cranelift, Winch) without `std`. Most of the work is done by
  `blob/std` (crate `watigo-blob-std`), a stand-in `std` that the patched
  crates depend on under the name `std`: it re-exports `core` and `alloc`,
  takes `HashMap`/`HashSet` from hashbrown, and has a spinning `Mutex` and
  a `Path` that is only a name. It has no `fs`, `io`, `thread` or `time`.
  The patch itself:
  - changes `Cargo.toml` wiring so the compiler features don't turn on
    `std`, and adds the `std` dependency;
  - gates code that needs the operating system on `std`: pass timing and
    writing CLIF to files in wasmtime-cranelift, the file-reading
    `CodeBuilder` APIs in wasmtime, host feature detection in
    cranelift-native (unused, since the target is explicit);
  - adapts to hashbrown: keys at a type its `Equivalent` can infer, an
    explicit hasher for `IndexMap` (whose default, `RandomState`, is in
    `std`), and two declarations reordered for hashbrown's stricter
    drop check.
- **`cranelift-reserve-x28.patch`**: Cranelift's aarch64 backend never
  allocates x28, and so never saves or restores it.
- **`winch-reserve-x28.patch`**: Winch's aarch64 shadow stack pointer moves
  from x28 to x27, and x28 is never read or written.
- **`wasmtime-51-component-raw.patch`**: entry points for an embedder that
  lifts and lowers component values itself, as watigo's Go value codec
  does, instead of through Rust generics or `Val`:
  - `Func::call_raw_dynamic`: calls a component function with
    caller-supplied `lower` and `lift` callbacks, optionally deferring the
    post-return call (`PostReturn::finish`) so the results can be copied out
    of guest memory first.
  - `RawHostFn` and `Linker::func_new_raw`: a host function that lifts its
    parameters, runs, and lowers its results itself, type-checked when
    linked. Each component gets its own copy (`for_component`), which can
    keep what it learns about that component for as long as the component
    is in use.
  - `ResourceType::as_host_dynamic` made public, and the `Source`,
    `Destination` and `PostReturn` types exported through
    `component::__internal`.
- **`wasmtime-51-no-pulley.patch`**: drops the Pulley interpreter backend,
  which wasmtime's Cranelift always includes and the blob never uses.
- **`wasmtime-51-custom-parallel.patch`**: a `custom-parallel` feature that
  runs compilation's parallel loops through `wasmtime_parallel_run`, which
  the embedder provides, in place of rayon. See
  [compilation.md](compilation.md#parallel-compilation).

## Generated Go code

The WASI bindings, the bindings the generated-code tests use, and the
example's bindings come from `cmd/witgen`:

```sh
go generate ./wasi ./internal/gentest ./examples/plugin
```

Each removes its output directory first (`wasi/bindings`,
`internal/gentest/watigo`, `examples/plugin/bindings`). The WIT they're
generated from is `wasi/wit`, `tools/{testcomp,rescomp,worldcomp}/wit` and
`examples/plugin/wit`. Regenerate after changing witgen or any of that WIT.
[witgen.md](witgen.md) describes the output.

`go generate ./examples/core` rebuilds `examples/core/shout.wasm` from its
`.wat` with `wasm-tools`.

## Test guests

The test components are Rust crates in `tools/`, each with a `build.sh`
that builds it and writes it to `internal/testdata`:

| Script | Output | What |
|---|---|---|
| `tools/testcomp/build.sh` | `guest.wasm` | The main test component (`watigo:test/guest`) |
| `tools/rescomp/build.sh` | `resguest.wasm` | Resources (`watigo:res/res`) |
| `tools/worldcomp/build.sh` | `worldguest.wasm` | World-level imports and exports |
| `tools/wasicomp/build.sh` | `wasicmd.wasm` | A `wasi:cli/command` |
| `tools/httpcomp/build.sh` | `httpproxy.wasm` | A `wasi:http/proxy` (built with `--offline`: fetch its crates first) |
| `tools/sockcomp/build.sh` | `sockcmd.wasm` | A `wasi:cli/command` using `wasi:sockets` (built with `--offline`) |

`examples/plugin/guest/build.sh` builds the examples' component,
`examples/plugin/plugin.wasm`.

After rebuilding a guest, regenerate its precompiled artifacts (below). If
its WIT changed, also run `go generate ./internal/gentest`.

## Test artifacts

`internal/testdata` holds precompiled artifacts, for the tests of the
runtime-only build and for tests that check compiled output. There is one
set per architecture: `<name>.cwasm` for arm64 and `<name>.x86_64.cwasm`
for amd64. All are compiled for the baseline CPU, so they load on any
machine of their architecture, and for signal-based traps.

- **`basic.cwasm`**, a core module, is compiled by `tools/refcompile`:
  stock wasmtime 51.0.1 with the blob's engine configuration, built against
  the patched `cranelift-codegen` in `blob/vendor` and tagged with the
  blob's build id. `TestPrecompileMatchesNative` checks that the blob's
  compiler makes the same bytes.
- **The test components' artifacts** (`guest`, `resguest`, `worldguest`,
  `wasicmd`, `httpproxy`, `sockcmd`) are compiled by the blob itself, in
  `TestWriteArtifacts`.

To regenerate everything, after rebuilding the blobs:

```sh
(cd tools/refcompile && PATH=$HOME/.rustup/toolchains/1.97.1-aarch64-apple-darwin/bin:$PATH cargo build --release)
internal/testdata/generate.sh           # .wat -> .wasm, and basic.cwasm
internal/testdata/generate.sh x86_64    # basic.x86_64.cwasm
WATIGO_WRITE_ARTIFACTS=1 go test -run TestWriteArtifacts ./internal/testenv
WATIGO_WRITE_ARTIFACTS=1 GOARCH=amd64 go test -run TestWriteArtifacts ./internal/testenv
```

refcompile's build script reads the build id from `blob/`, so build it
after the blob's sources are final. The amd64 `TestWriteArtifacts` runs
the amd64 compiler blob, under Rosetta on Apple silicon.

## Tests

The test matrix:

```sh
go test ./...                                   # native: darwin/arm64
GOARCH=amd64 go test ./...                      # darwin/amd64, under Rosetta on Apple silicon
go test -tags watigo_nocompiler ./...           # the runtime-only build
GOARCH=amd64 go test -tags watigo_nocompiler ./...
go test -race ./...
go test -tags watigo_pin ./...                  # the pinning code path, on Go 1.27
GOOS=windows go vet ./...                       # windows/arm64 builds and vets
GOOS=windows GOARCH=amd64 go vet ./...
```

- **The runtime-only build** runs the tests that don't need the compiler,
  loading the precompiled artifacts where the others compile; tests that
  need the compiler are built out or skip.
- **`-tags watigo_pin`** selects `component/taperefs_pin.go`, which pins
  the Go memory native code reads during a call with `runtime.Pinner`.
  Builds with Go releases not yet checked to keep heap objects in place
  (1.28 on) use it. Go 1.27 never moves heap objects, so by default it only
  keeps that memory alive; the tag tests the pinning version on 1.27.
- **`WATIGO_SIGNAL_TRAPS=0`** turns off watigo's signal handlers and makes
  engines check bounds explicitly (see [traps.md](traps.md)). The test
  artifacts are for signal-based traps, so the tests in the root package and
  `internal/testenv`, which load them, fail in this mode; the other
  packages' tests pass.

### Linux

The Linux tests run in Docker, with the `golang:1.27` image and the
repository mounted. Volumes keep Go's build and module caches between runs:

```sh
# from the repository root
docker run --rm -v $PWD:/src -v watigo-gocache:/root/.cache/go-build -v watigo-gomod:/go/pkg/mod \
  -w /src -e CGO_ENABLED=0 golang:1.27 go test ./...

# linux/amd64, emulated on an arm64 host
docker run --rm --platform linux/amd64 -v $PWD:/src -v watigo-gocache:/root/.cache/go-build -v watigo-gomod:/go/pkg/mod \
  -w /src -e CGO_ENABLED=0 golang:1.27 go test ./...
```

Add `-tags watigo_nocompiler` to `go test` for the runtime-only build.
`CGO_ENABLED=0` matches how watigo is meant to be built: the image has a C
compiler, so cgo would otherwise be on. linux/arm64 is where x28 matters:
Go's signal handler there reads the current goroutine from it (see
[platforms.md](platforms.md)).

### Windows

Windows needs a Windows machine (arm64 or amd64), or CI: run `go test ./...`
in a copy of the repository there. Locally, `GOOS=windows go vet ./...` checks
that the Windows code builds. Tests in the root package read
`internal/testdata` relative to their package directory; the tests that use
`internal/testenv` find it through `$WATIGO_TESTDATA` when set, for test
binaries built elsewhere (`GOOS=windows go test -c`) and run on the Windows
machine.

### CI

`.github/workflows/ci.yml` runs on every push to `main` and every pull
request:

- **check:** `gofmt`, and `go vet` with and without `watigo_nocompiler` for
  all six platforms, and for `bench/`. Vet runs with `-framepointer=false`:
  its framepointer check, a heuristic that exempts only package runtime,
  reports `internal/rt`'s stack switches, which install another stack's
  frame pointer, as clobbering it.
- **test:** `go test ./...`, with and without `watigo_nocompiler`, with
  `CGO_ENABLED=0`, on linux, macOS and Windows: linux and Windows on both
  arm64 and amd64, macOS on arm64.
- **test-darwin-extra:** on macOS arm64, the amd64 tests under Rosetta,
  `-race` and `-tags watigo_pin`.
- **blobs:** `blob/build-canonical.sh` on a linux/arm64 runner, failing if
  the blobs or `THIRD_PARTY_LICENSES` differ from the checked-in ones. So
  every commit's blobs are shown to be what its sources build.

The actions are pinned to commits, which Dependabot
(`.github/dependabot.yml`) keeps up to date; the blob build's container is
pinned by digest. Go is the latest 1.27 release.

The test guests and their artifacts aren't rebuilt in CI: their tests fail
if an artifact doesn't match the blob's build id.

## Benchmarks

The packages have Go benchmarks of their hot paths:

```sh
go test -run '^$' -bench . .                   # calls, host round trips, memory access, locals
go test -run '^$' -bench . ./internal/rt       # the Go/native transition
go test -run '^$' -bench . ./component         # component calls, instantiation, Bind
go test -run '^$' -bench . ./internal/gentest  # calls through generated bindings
go test -run '^$' -bench . ./wasi              # commands, HTTP proxy
```

`bench/` compares watigo with stock wasmtime 51 from Rust on the same
scenarios and guest components (described in `bench/SCENARIOS.md`):
watigo through witgen bindings, and wasmtime with its default
configuration and with watigo's features and engine configuration, so the
difference is the cost of Go. It is a separate Go module.

```sh
bench/run.sh                                # all scenarios, -count 5 -benchtime 1s
bench/run.sh -count 1 -bench 'add|echo'     # a subset
```

`run.sh` saves the raw benchmark lines in `bench/results.txt` and prints a
table of medians. `bench/README.md` has the commands to run each harness on
its own. The native harness needs the `1.97.1` Rust toolchain and uses
stock wasmtime from crates.io, compiling the guests' `.wasm` itself.
