# watigo

watigo runs WebAssembly in Go with [wasmtime](https://wasmtime.dev),
without cgo. wasmtime, with its Cranelift and Winch compilers, is built as a
native code blob that is embedded in the Go package. watigo loads the blob
into the process itself and calls it directly from Go.

- **Core modules and components.** Core wasm with linking, references,
  GC, exceptions and tail calls, and the component model with resources.
  Wasm threads aren't supported.
- **WASI 0.2 in Go:** cli, io, clocks, random, filesystem and http.
- **Go bindings from WIT** (`cmd/witgen`), or binding by reflection.
- **No cgo.** It builds with `CGO_ENABLED=0` on arm64 and amd64, for
  darwin, linux and windows.
- **Limits and cancellation.** Memory, table, instance and handle limits
  per store, with defaults safe for untrusted guests, and a
  `context.Context` on every call that runs wasm.

```sh
go get github.com/partite-ai/watigo
```

watigo needs Go 1.27 or later.

**Status:** watigo is before 1.0. Its API may change in any minor release
until then.

## A core module

```go
engine, err := watigo.NewEngine() // a configuration: share one
module, err := engine.CompileModule(wasm)
defer module.Close()

store := watigo.NewStore(engine) // instances and their state
defer store.Close()

// Imports by name. A host function's Go types are checked against its
// wasm type when it is defined.
linker := watigo.NewLinker()
double := watigo.FuncType{Params: []watigo.ValType{watigo.I32}, Results: []watigo.ValType{watigo.I32}}
err = linker.DefineFunc("env", "double", double, func(x int32) int32 { return x * 2 })
inst, err := linker.Instantiate(ctx, store, module)

run, err := inst.Func("run")
stack := []uint64{21} // parameters in, results out
err = run.Call(ctx, stack)
```

## A component, with WASI

```go
engine, err := watigo.NewEngine()
c, err := component.Compile(engine, wasm)

linker := component.NewLinker(engine)
err = wasi.Define(linker)            // WASI, implemented in Go
pre, err := linker.InstantiatePre(c) // check and resolve imports once
cmd, err := wasi.NewCommand(pre)

// Per run: a store with its own WASI, and an instance in it.
store := watigo.NewStore(engine, wasi.WithConfig(wasi.Config{Stdout: os.Stdout}))
defer store.Close()
inst, err := pre.Instantiate(ctx, store)
code, err := cmd.Run(ctx, inst)
```

For a component's own interfaces, witgen generates Go packages from its
WIT. An import becomes a Go interface to implement, and an export becomes
methods to call:

```sh
go run github.com/partite-ai/watigo/cmd/witgen -wit wit -out bindings -pkg example.com/app/bindings
```

```go
err = host.Define(linker, func(*watigo.Store) host.Impl { return myHost })
...
g, err := greeter.Bind(inst)
s, err := g.Greet(ctx, "world")
```

witgen needs [wasm-tools](https://github.com/bytecodealliance/wasm-tools)
on `PATH`.

## Examples

[examples/](examples) has complete programs. Run them from the repository
root, as in `go run ./examples/core`.

| Example | Shows |
|---|---|
| [core](examples/core) | a core module: exports, a string through memory, a host function, a trap |
| [component](examples/component) | a component through bindings generated from its WIT |
| [dynamic](examples/dynamic) | the same component without generated code |
| [instances](examples/instances) | an instance per request, concurrently, with per-request state |

## Packages

| Package | |
|---|---|
| `watigo` | engines, stores, limits, per-store host state (`Local`), core modules, linking, calls, traps, cancellation |
| `component` | the component model: compiling, linking, instantiating, calling, resources, Go values |
| `component/types` | component-model types as plain data |
| `wasi` | WASI 0.2: cli, io, clocks, random, filesystem, http (sockets is a stub) |
| `cache` | a compile cache in a directory |
| `cmd/witgen` | Go bindings from WIT |

## Builds

The embedded blob, gzipped, is 2.8 MB on arm64 and 3.5 MB on amd64. Build
with `-tags watigo_nocompiler` to leave the compilers out (about 0.45 MB):
that build only runs code compiled ahead of time
([compilation.md](docs/compilation.md)).

## Docs

[docs/](docs/README.md) covers the API in depth, and how watigo works:

- [core.md](docs/core.md): engines, stores, limits, core modules, host
  functions, linking, references, cancellation, traps, memory.
- [component.md](docs/component.md), [resources.md](docs/resources.md),
  [witgen.md](docs/witgen.md): the component model.
- [wasi.md](docs/wasi.md): configuring WASI, filesystems, HTTP.
- [compilation.md](docs/compilation.md): compilers, precompiled
  artifacts, the compile cache.
- [runtime.md](docs/runtime.md), [traps.md](docs/traps.md),
  [platforms.md](docs/platforms.md): how the blob is loaded and called, how
  traps work, and what differs between platforms.
- [development.md](docs/development.md): building the blob, the wasmtime
  patches, tests and benchmarks.

## Security

watigo is meant to run untrusted wasm. Report vulnerabilities privately:
see [SECURITY.md](SECURITY.md).

## License

watigo is licensed under the Apache License 2.0 with LLVM Exception, as
wasmtime is: see [LICENSE](LICENSE). The embedded blobs contain wasmtime,
Cranelift and other Rust crates, under their own licenses:
[THIRD_PARTY_LICENSES](THIRD_PARTY_LICENSES).
