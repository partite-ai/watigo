# watigo docs

What watigo is, and how to start, is in the [README](../README.md).

Using watigo:
- [core.md](core.md): engines, stores, limits, `Local`, core modules,
  calls, linking, references, cancellation, traps and errors, memory, wasm
  proposals.
- [component.md](component.md): the component-model API: compiling,
  linking, pre-instantiation, sharing across goroutines, the call API, Go
  values, binding by reflection.
- [resources.md](resources.md): resources implemented in Go and in
  components, handles, ownership rules.
- [witgen.md](witgen.md): generating Go bindings from WIT.
- [wasi.md](wasi.md): WASI: configuration, limits, filesystems, HTTP,
  commands and proxies.
- [compilation.md](compilation.md): Cranelift and Winch, the runtime-only
  build, artifacts, the compile cache, parallel compilation.

How it works:
- [runtime.md](runtime.md): the blob, how Go loads and calls it, the
  execution model, threads, memory.
- [traps.md](traps.md): traps, signal and exception handlers, guard
  regions, stack overflow.
- [platforms.md](platforms.md): what differs between architectures and
  operating systems, CPU features.

Working on watigo:
- [development.md](development.md): building the blob, the wasmtime
  patches, generated code, test guests and artifacts, the test matrix,
  benchmarks.
