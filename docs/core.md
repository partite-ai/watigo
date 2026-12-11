# Core modules: the `watigo` package

The root package, `github.com/partite-ai/watigo`, has the engine and the
store that everything else runs in, and an API for core wasm modules:
compiling, linking, instantiating, calling, host functions, memories,
globals, tables, values of reference types (`Ref`), cancellation and limits.

Components ([component.md](component.md)) run in the same `Engine` and
`Store`, under the same limits and cancellation, and use `Local` for host
state. This doc covers what the two share and the core-module API. How the blob runs is in
[runtime.md](runtime.md), signals and guard regions in [traps.md](traps.md),
compilers and the compile cache in [compilation.md](compilation.md).

## Overview

```go
ctx := context.Background()

// An engine is a configuration: share one among everything that uses it.
engine, err := watigo.NewEngine()
if err != nil { ... }
module, err := engine.CompileModule(wasm)
if err != nil { ... }
defer module.Close()

// A store holds instances and their state: one per request or goroutine.
store := watigo.NewStore(engine, watigo.WithLimits(watigo.Limits{MemoryBytes: 64 << 20}))
defer store.Close()

// A linker gives a module its imports by name. A host function is a wasm
// type and a Go function, checked against each other once, here.
linker := watigo.NewLinker()
i32 := watigo.FuncType{Params: []watigo.ValType{watigo.I32}, Results: []watigo.ValType{watigo.I32}}
if err := linker.DefineFunc("env", "double", i32, func(x int32) int32 { return x * 2 }); err != nil { ... }
inst, err := linker.Instantiate(ctx, store, module)
if err != nil { ... }

run, err := inst.Func("run") // look up once, call many times
if err != nil { ... }
var stack [2]uint64 // room for the larger of the parameters and the results
stack[0] = 21
if err := run.Call(ctx, stack[:]); err != nil { ... }
result := int32(stack[0])
```

`examples/core` is a complete program: exports, a string passed through
memory, a host function, and a trap.

## Engine

```go
func NewEngine(opts ...EngineOption) (*Engine, error)
func WithCompiler(c Compiler) EngineOption        // Cranelift (default) or Winch
func WithCache(c Cache) EngineOption              // compile through a Cache
func WithParallelCompilation(n int) EngineOption  // compile on up to n threads
func WithBaselineCPU() EngineOption               // artifacts that load on any CPU of the architecture
func (e *Engine) CompileModule(wasm []byte) (*Module, error)
func (e *Engine) Precompile(wasm []byte) ([]byte, error)
func (e *Engine) DeserializeModule(b []byte) (*Module, error)
func (e *Engine) ArtifactVersion() string
func (e *Engine) Close() error

const HasCompiler // false in a -tags watigo_nocompiler build
const Target      // the target triple artifacts are compiled for
```

An engine is a configuration, safe for concurrent use. Modules and
components are compiled for one engine and run only in its stores: using
one with another engine's store or linker returns an error (cross-`Engine`
instantiation is not supported). So:

- **Share an engine among everything with the same configuration.** Work
  compiled for one engine can't be used with another: the same code loaded
  on two engines is compiled twice, unless both compile through a `Cache`
  and have the same `ArtifactVersion`.
- **Make one engine per configuration you need,** such as a Winch engine
  beside a Cranelift one. An engine itself costs about 1 KB; the code is
  in the modules and components.
- **The epoch is per engine** (see Cancellation): a store's cancellation
  costs every running store of the same engine one pass through its epoch
  callback, and stores of other engines nothing.

The options, the compilers, artifacts and the `Cache` interface (with
`cache.Dir`, a cache in a directory) are described in
[compilation.md](compilation.md). In a build without the compiler,
`CompileModule` and `Precompile` return `ErrNoCompiler` unless the engine's
cache has the artifact; `DeserializeModule` always works.

`Engine.Close` frees the engine. What was made from it before keeps
working: modules, components, linkers, pre-instantiations and stores each
hold their own handle to wasmtime's engine, so they go on instantiating and
calling, and cancellation still works (`TestUseAfterEngineClose`, in the
root package and `internal/gentest`). A store or linker made after `Close`
starts closed. `Close` must not
run concurrently with any other use of the engine: that may crash the
process.

## Store

```go
func NewStore(e *Engine, opts ...StoreOption) *Store
func WithLimits(l Limits) StoreOption
func WithLocal[T any](l *Local[T], v *T) StoreOption
func WithHostCallObserver(o HostCallObserver) StoreOption
func (s *Store) Instantiate(ctx context.Context, m *Module, imports []Extern) (*Instance, error)
func (s *Store) MemoryUsed() (int, error)
func (s *Store) Close() error
```

A store holds instances and everything they make: memories, tables,
globals, GC heaps, the reference values Go holds, component resources, and a native stack that
every call into the store runs on. It runs one call at a time and is not
safe for concurrent use; separate stores run in parallel. Make one per
request or per goroutine, and close it.

- **`Close` frees everything** the store holds, and returns its memory to
  the OS however large it grew (`TestCloseFreesMemory`). Later use of the
  store or anything from it returns `ErrClosed`, except `Memory.Data`
  (see [Memory](#memory)). Closing again does nothing.
- **Inside a call** into the store, as from a host function, `Close`
  returns `ErrStoreBusy`.
- **Nested calls.** A host function may use the store calling it as any
  other code does: call its exports, look up exports, instantiate. Such
  calls nest in the call running the host function, up to 16 deep; a call
  past that returns `ErrTooDeep`. Uses that run no wasm, such as looking
  up an export, work at any depth.
- **Abandoned calls close the store.** A call that ends without returning,
  as by `runtime.Goexit` in a host function or a panic inside the runtime
  itself, leaves wasm frames that can never resume, so the store is closed.
  A panic in a host function doesn't: it traps the call (see
  [Traps and errors](#traps-and-errors)).

There are no finalizers: an unclosed store holds its memory and native
stack until the process exits.

## Limits

```go
type Limits struct {
	MemoryBytes   int // all linear memories, GC heaps and tables, 8 bytes per table element
	TableElements int // per table
	Instances     int // core instances ever made, including each one a component makes
	Memories      int // linear memories ever made
	Tables        int // tables ever made
	Handles       int // component resource handles held at once
}
```

A zero field is its default and a negative one no limit. Every limit has a
default, so a store is safe for an untrusted guest as made:

| Field | Default | Past the limit |
|---|---|---|
| `MemoryBytes` | `DefaultMemoryBytes`, 4 GiB | `memory.grow` and `table.grow` return -1; `Table.Grow` and instantiation fail |
| `TableElements` | `DefaultTableElements`, 1,000,000 | `table.grow` returns -1 |
| `Instances` | `DefaultInstances`, 1000 | instantiation fails |
| `Memories` | `DefaultMemories`, 10 | instantiation fails |
| `Tables` | `DefaultTables`, 100 | instantiation fails |
| `Handles` | `DefaultHandles`, 100,000 | making a handle fails, which traps the guest |

- **`MemoryBytes` is a total** over all the store's memories, GC heaps and
  tables, not a per-memory cap: a component has several memories.
  Growth past it fails as at a memory's maximum: `memory.grow` returns -1
  and the guest decides what that means (Rust aborts, which traps). There
  is no separate out-of-memory error. 4 GiB is all a 32-bit memory can
  address; a host running many guests should set it to what it can
  afford.
- **`MemoryUsed`** is what the store has been allowed to grow to, the
  number `MemoryBytes` caps. It never goes down: wasmtime frees memories
  only with the store.
- **The count may be more than the store has, never less.** Growth is
  counted when it is allowed, and stays counted if it then fails, as when
  the OS can't provide the memory or a later part of an instantiation
  fails. Growth that would fail anyway is refused before it is counted:
  past a memory's or table's maximum, or past a memory's 4 GiB
  reservation.
- **Counts limit what size doesn't.** Each linear memory reserves 4 GiB of
  address space ([runtime.md](runtime.md)), however small it is, so a store
  making many empty memories could use up the process's address space and
  make every other store fail. The defaults keep a store to about 40 GiB
  of reservations, so a process has room for thousands of stores, and are
  enough for every component we know of (one memory, a few tables, some
  dozens of core instances). The counts never go down: an instance counts
  until the store is closed.
- **`Handles`** applies to components: owned and borrowed handles to
  resources, Go's or guests', in all a store's tables
  ([resources.md](resources.md)). It bounds what a guest can make the host
  hold, such as WASI streams and HTTP fields. Tables never shrink, so it
  counts the most handles held at once.
- **Limits are fixed when the store is made.** wasmtime reads them through
  a limiter that takes the store itself, so changing them later couldn't
  happen inside a call; and lowering one after instantiating would do
  nothing useful.

`limits_test.go` covers each limit, its default, zero as the default and
negative as none.

## Host state: `Local`

```go
func NewLocal[T any](new func(*Store) *T) *Local[T]
func (l *Local[T]) Get(s *Store) *T
func WithLocal[T any](l *Local[T], v *T) StoreOption
```

A `Local` is a value each store keeps for whoever made the `Local`: a host
implementation's state, kept apart from any other implementation's. One
definition, such as a function defined once in a `component.Linker`, can
serve many stores, each with its own value.

- A store's value is the one `WithLocal` gave it. Otherwise, when `Get`
  finds no value, it calls `new` and keeps the result; with a `nil` `new`,
  `Get` returns `nil`.
- The store lets go of its values when it is closed: `Get` on a closed
  store returns `nil`.
- `WithLocal` gives every store made with that option the same `v`: an
  option reused across stores shares `v` among them. For a value per
  store, use `new`, or a fresh option per store.
- **Make Locals once, as package-level variables,** as context keys are.
  Each `NewLocal` takes a slot index for the life of the process, and a
  store's values are a slice indexed by it: Locals made per request would
  grow every store's slice without end.
- `Get` is an index into that slice: 1.8 ns (`BenchmarkLocalGet`, Apple M4
  Pro). Like the store's other methods, it is for one goroutine at a time.

```go
type request struct {
	user string
	log  strings.Builder
}

// requests is each store's request: the one it was made for.
var requests = watigo.NewLocal[request](nil)

func logHost(c *watigo.Caller, stack []uint64) error {
	r := requests.Get(c.Store())
	fmt.Fprintf(&r.log, "%s: %d\n", r.user, int32(stack[0]))
	return nil
}

func serve(ctx context.Context, engine *watigo.Engine, r *request) {
	store := watigo.NewStore(engine, watigo.WithLocal(requests, r))
	defer store.Close()
	...
}
```

Package `wasi` keeps its configuration and state this way: `wasi.WithConfig`
is a `WithLocal` option, and each store's WASI state is a `Local` whose
`new` builds it from that configuration ([wasi.md](wasi.md)).
`examples/instances` gives each request's store its own state.

For core modules, a host function made for one store's instances can also
capture that store's state in its closure. A single untyped
`Store.Data` slot would be the alternative to `Local`; it isn't provided
because every host implementation in a store (WASI, generated bindings, the
application's own) would compete for it.

## Modules

```go
func (m *Module) Imports() []ImportType // Module, Name, Kind; in order
func (m *Module) Exports() []ExportType // Name, Kind
func (m *Module) Close() error
```

A `Module` is compiled code, held in memory until `Close`: about the size
of its precompiled artifact, for every module loaded. Loading the same wasm
twice, on one engine or two, holds two copies, so load each module once and
share it. It can be instantiated in any number of stores of its engine,
from any goroutines; instances share its code. `Close` frees it; instances already made from
it are unaffected. Close a module only when nothing else is using it.

`CompileModule`, `Precompile` and `DeserializeModule` reject empty input.
`DeserializeModule` loads artifacts made by a compatible build (see
`ArtifactVersion` in [compilation.md](compilation.md)), and runs them as
native code: load only artifacts you trust.

## Calls: a stack of slots

```go
func (i *Instance) Func(name string) (*Func, error)
func (f *Func) Type() FuncType
func (f *Func) Call(ctx context.Context, stack []uint64) error
```

A core function's values pass between Go and wasm in one stack of 64-bit
slots, both ways: calling an export, and in a host function. The caller
puts the parameters in `stack`, in order, and reads the results from it
after the call, where they have overwritten the parameters. This is the
shape of wazero's `CallWithStack`, and of wasmtime's `call_unchecked`,
which the blob uses.

- **Values.** One slot each, and two for a `v128`: its low 64 bits, then
  its high, which are bytes 0-7 and 8-15 of its `Vec128` read as
  little-endian. Integers are zero-extended: an `i32` result in `stack[0]`
  reads as `int32(stack[0])`, and an `i32` parameter is taken from the low
  32 bits. Floats are their bits (`math.Float64frombits`,
  `math.Float32frombits(uint32(...))`). Values of reference types
  (anyref, externref, exnref, funcref) are `Ref`s
  ([Reference values](#reference-values-ref)).
- **Sized by the caller.** `stack` must have room for the larger of the
  parameters and the results. A shorter one is an error and nothing is
  called. `Func.Type` gives the function's type; there is no separate arity
  check.
- **Failure leaves `stack` as it was.**
- **No allocation.** A stack reused across calls, or an array on the Go
  stack, makes a call allocate nothing. `Call` is meant to be wrapped by
  code that knows the types, sizing the stack once.

`Func` returns an error if there is no exported function by that name.
Each `Func` and `Memory` lookup makes an object that the store holds until
it closes, so look exports up once, not per call. (`Instance.Export`
caches: looking a name up again returns the same `Extern`.)

Measured on an Apple M4 Pro (darwin/arm64), `go test -bench`:

| Benchmark | Time |
|---|---|
| `BenchmarkCallAdd`: Go → wasm `add(i32, i32)` | 33 ns, 0 allocs |
| `BenchmarkCallHostRoundTrip`: Go → wasm → Go host function → back | 66 ns, 0 allocs |
| `BenchmarkHostCallbacks1000`: one call making 1000 host calls | 28.5 µs (about 28 ns a host call) |
| `BenchmarkMemoryData`: `Memory.Data` | 17 ns |
| `BenchmarkRefCall`: passing and returning an externref, then `Release` | 108 ns, 0 allocs |
| `BenchmarkRefHostCall`: an externref through a host function and back | 195 ns, 0 allocs |

Where a call's time goes, and why native code runs in syscall mode, is in
[runtime.md](runtime.md).

## Host functions

```go
func NewHostFunc(t FuncType, fn any) (*HostFunc, error)
func (h *HostFunc) Type() FuncType

func (c *Caller) Store() *Store
```

A `HostFunc` is a wasm function type and the Go function that runs it,
checked against each other when it is made. It is an `Extern`, which a
`Linker` defines under an import's name (`Linker.DefineFunc` makes and
defines one) and `Store.Instantiate` takes at an import's position. One
`HostFunc` can serve any number of instances and stores.

- **Two forms of Go function.** The stack form, `func(ctx context.Context,
  c *Caller, stack []uint64) error`, reads and writes raw slots (below): 28 ns a host call, with no
  allocation (`BenchmarkHostCallbacks1000`). The typed form,
  `func([context.Context,] [*Caller,] P1, ..., Pn) (R1, ..., Rm[, error])`,
  takes and returns Go values, through reflection: about 130 ns and 3
  allocations a host call (`BenchmarkTypedHostCallbacks1000`).

  | wasm | Go |
  |---|---|
  | `i32` | `int32` or `uint32` |
  | `i64` | `int64` or `uint64` |
  | `f32`, `f64` | `float32`, `float64` |
  | `v128` | `Vec128` |
  | a reference type | `Ref` |

  A Go function that doesn't fit the type is an error from `NewHostFunc`,
  naming the parameter or result ("parameter 0: int64 is int64; i32 needs
  int32 or uint32").
- **It declares its type,** as wasmtime's `Func::new` takes a `FuncType`.
  wasmtime checks the import against it when instantiating, so a host
  function never runs with a type it wasn't written for; a mismatch fails
  instantiation ("incompatible import type").
- **Concrete reference types.** A `ValType` can't name a concrete
  reference type, such as `(ref null $t)` for a struct type the module
  defines. In a host function's `Type`, `NullableConcreteRef` and
  `NonNullRef` stand for whatever reference type the import has at that
  position, which must be of that kind.
- **The stack**, in the stack form, holds the parameters as `Func.Call`'s
  does, and the function writes the results over them, so read every
  parameter before writing a result. It has exactly the room for the larger
  of the parameters and the results, and its slots past the parameters
  start zeroed: a result the function doesn't write is 0. It is valid only
  until the function returns.
- **The context** is the one of the call that reached the host function;
  pass it (or one derived from it) to any call the host function makes back
  into wasm. The `Caller` is valid only during the call.
- **Errors and panics.** The function's error ends the call: wasm can't catch it,
  and the outermost `Call` returns that error itself. A panic traps the
  call with a `*Trap` (`TrapHostPanic`). See
  [Traps and errors](#traps-and-errors).

## Linking and externs

```go
func NewLinker() *Linker
func (l *Linker) Define(module, name string, x Extern) error
func (l *Linker) DefineFunc(module, name string, t FuncType, fn any) error // NewHostFunc(t, fn), defined
func (l *Linker) DefineInstance(module string, inst *Instance) error       // all of inst's exports
func (l *Linker) Instantiate(ctx context.Context, s *Store, m *Module) (*Instance, error)

type Extern interface{ Kind() ExternKind } // *Func, *Table, *Memory, *Global, *Tag, or a *HostFunc

func (i *Instance) Export(name string) Extern // nil if there is none
func (i *Instance) Exports() []ExportType
func (i *Instance) Memory(name string) (*Memory, error)

func (g *Global) Type() GlobalType
func (g *Global) Get() (uint64, error) // as Func.Call's values; a reference value is a new Ref
func (g *Global) Set(v uint64) error   // the global must be mutable
func (g *Global) GetV128() (Vec128, error)
func (g *Global) SetV128(v Vec128) error

type Vec128 [16]byte // a v128: its bytes in wasm's (little-endian) order
func (t *Table) Size() uint64
func (t *Table) Grow(delta uint64) (uint64, error) // adds null elements, returns the old size
```

Core modules link as in wasmtime: an instance's exports satisfy another's
imports, in the same store.

- **Imports by name: `Linker`.** A linker holds definitions by module and
  name: host functions, and exports of instances. `DefineInstance` defines
  all of an instance's exports under one module name, as a library's.
  `Linker.Instantiate` looks up each import the module declares. A linker
  is safe for concurrent use, and one of host functions can serve every
  store; an instance's exports can only be imported in that instance's
  store. Defining a name twice is an error.
- **Imports by position: `Store.Instantiate`** takes the imports in the
  order `Module.Imports` lists them, as wasmtime's `Instance::new` does, for
  code that resolves them itself. Both run the start function under their
  context.
- **Errors.** An import the linker doesn't define, or defines as another
  kind, fails naming it ("import env.log (function) is not defined"). So do
  an import of the wrong type, a `nil` import, an export of an instance in
  another store, and, by position, too few or too many imports.
- **Shared state.** Imported memories, tables, globals and tags are the
  exporter's own: a library module can write a program's memory, move its
  stack pointer global, add functions to its table and throw exceptions
  with its tag, as `TestLinking` does with `internal/testdata/linkmain.wat`
  and `linklib.wat`.

A component can import a core module; `component.Linker.DefineModule`
supplies a compiled `*watigo.Module` for it ([component.md](component.md)).

Not available from Go:

- making memories, tables, globals or tags (a module can define them and
  export them);
- reading or writing table elements;
- freeing an instance before its store (wasmtime can't).

## Reference values (`Ref`)

```go
type Ref uint64

func (s *Store) NewExternRef(v any) (Ref, error) // an externref holding a Go value
func (s *Store) ExternValue(r Ref) (any, error)  // its Go value
func (s *Store) Keep(r Ref) error                // keep past the host function it was made in
func (s *Store) Release(r Ref) error
```

A `Ref` is Go's handle to a value of one of wasm's reference types: an
anyref, externref, exnref or funcref, or a value of one of their subtypes,
including structs, arrays and `i31ref`s. Go never sees the value itself,
which for GC types is an index into the GC heap that a collection may free
or move, and for a funcref a pointer into the store. The store keeps the
values Go holds in a table, which roots them so wasm's collector keeps them
alive, and a `Ref` is a handle into that table. Refs pass through
`Func.Call`, host functions and `Global.Get`/`Set` as their `uint64` values; 0
is null.

- **Lifetimes.** A `Ref` made inside a host function is released when the
  host function returns, unless kept with `Keep`. That covers Refs passed to
  it, Refs returned by calls it makes, and those it makes with
  `NewExternRef`; so a host function called a million times leaks nothing,
  and one returning a new externref needn't release it. Other Refs (results
  of calls from outside host functions, `Global.Get`'s) are held until
  `Release`, or until the store closes: release them, or a long-lived store
  grows.
- **Checked.** A `Ref` passed to wasm must match the type there, or the
  call fails without running ("argument 0: an externref that isn't ...");
  host functions' results are checked the same way. A released or made-up
  value is an error, never a pointer to call: a handle carries its slot's
  generation, so a stale one doesn't name whatever took its slot.
- **Externrefs and Go values.** `NewExternRef` makes an externref holding
  any Go value, and `ExternValue` returns it. The store keeps the Go values
  in a table; when wasm's collector frees an externref, its value is
  dropped from the table, which `NewExternRef` sweeps as it grows.
- **Opaque.** Apart from externrefs' Go values, Go can't look inside a
  `Ref`: there is no API to read or make structs and arrays, read an
  `i31ref`, or compare two reference values.
- **Cost.** Functions with no reference types in their signatures take
  wasmtime's unchecked path; those with them translate handles and check
  types (108 ns for an externref call and its `Release`, against 33 ns for a
  plain call; see the table above).

**GC** uses wasmtime's deferred reference counting collector (DRC).
Wasmtime's copying collector, which it would otherwise choose, is
documented as not yet functional. DRC can't collect cycles: cyclic garbage
lives until the store is closed (`TestGCCyclesFreedByClose`). With a store
per request that rarely matters; a long-lived store running a program that
makes cyclic garbage grows. Collections run correctly in calls nested
through Go host functions (`TestGCNestedCollections`).

Components never pass GC references (the canonical ABI has none), though a
component may use GC inside.

## Exceptions

Exceptions are thrown and caught inside wasm. An exnref a module returns
reaches Go as a `Ref`, and can be passed back to be rethrown or inspected
by wasm.

An exception that leaves wasm ends the call with an error that is not a
`*Trap` (its message contains "thrown Wasm exception"). Exceptions don't
cross Go: thrown in a call nested in a host function, the exception is
that call's error, which the host function returns, which ends its caller's
call; a `try_table` around the host call doesn't catch it.

## Contexts and cancellation

Every method that may run wasm takes a `context.Context`:
`Linker.Instantiate` and `Store.Instantiate` (for the start function) and
`Func.Call` here, and the
component API's instantiation, calls and resource drops. Host functions get
the context of the call that reached them as their first parameter.

```go
ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
defer cancel()
err := run.Call(ctx, stack[:])
if trap, ok := errors.AsType[*watigo.Trap](err); ok && trap.Code == watigo.TrapInterrupt {
	// errors.Is(err, context.DeadlineExceeded) holds too.
}
```

- **A context that ends interrupts the call** at its next function call or
  loop iteration in wasm. The call returns a `*Trap` with code
  `TrapInterrupt` whose `Cause` is the context's error, so
  `errors.Is(err, context.Canceled)` and
  `errors.Is(err, context.DeadlineExceeded)` work. The store stays usable.
- **A context that is already done** makes the call return its error
  (`context.Canceled` itself, not a `*Trap`) without running anything.
- **Go code isn't interrupted.** A host function that blocks must watch
  its context itself; when it returns, the wasm it returns to is
  interrupted.
- **Nested calls.** A call nested in a host function with the host
  function's context is interrupted when the outer call's context ends. A
  nested call with a context of its own (a shorter timeout derived from it)
  can end without ending the outer call (`TestContextReachesNestedCall`).
- **How.** Cancellation is by wasmtime's epochs, hooked to the context. A
  call whose context can end (`ctx.Done() != nil`) registers a
  `context.AfterFunc` for its duration; a call with `context.Background()`
  registers nothing. When the context ends, the AfterFunc sets the store's
  interrupt flag and advances the engine's epoch. Every store has a
  deadline one epoch ahead and a callback that traps if its own flag is set
  and otherwise moves the deadline on. The epoch is per engine, so another
  store's cancellation costs a running store one pass through its callback
  and nothing else (`TestCancelIsPerStore`). The cancellation runs on the
  context's goroutine and touches only the flag and the epoch, never the
  store. Epoch checks are compiled into all code, whether or not a call's
  context can end.
- **There is no epoch API.** A deadline is `context.WithTimeout`.

**Host-call observer.** `WithHostCallObserver` makes a `HostCallObserver`
see every host function, and every Go resource destructor, that a call
into the store runs: `EnterHost(ctx)` before, `ExitHost(ctx)` after, with
the call's context, on the call's goroutine. It is for measuring the time a
call spends in wasm rather than in the host; wall time is the context's
business. It is per store and fixed when the store is made, and a store
without one pays nothing for it.

## Traps and errors

```go
type Trap struct {
	Code  TrapCode
	Msg   string // wasmtime's message, with the guest's backtrace
	Panic any    // a host function's panic value
	Stack []byte // and the stack it was raised on
	Cause error  // the context error that interrupted the call (TrapInterrupt)
}
func (t *Trap) Unwrap() []error // Panic, if it is an error, and Cause
```

What a call can return:

| Cause | Error |
|---|---|
| A trap in wasm: out-of-bounds access, division by zero, `unreachable`, stack overflow... | `*Trap` with wasmtime's code (`TrapMemoryOutOfBounds`, `TrapIntegerDivisionByZero`, `TrapUnreachable`, `TrapStackOverflow`...), or `TrapOther` |
| The call's context ended during the call | `*Trap`, `TrapInterrupt`, with `Cause` |
| The call's context was done before it | the context's error |
| A host function returned an error | that error, unchanged |
| A host function panicked | `*Trap`, `TrapHostPanic`, with `Panic` and `Stack` |
| An exception left wasm | an error that isn't a `*Trap` |
| The stack is too short, a `Ref` is stale or of the wrong type | an error; nothing ran |
| The store is closed | `ErrClosed` |
| 16 calls are already nested in the store | `ErrTooDeep` |

After a trap, a host error or an interrupt, the store and its instances
stay usable (`TestTraps`, `TestCallErrors`).

A host function can end a call with a particular error that callers can
test for with `errors.Is` by panicking with it: `Trap.Unwrap` returns the
panic value when it is an error. WASI's `exit` works this way.

The package's sentinel errors: `ErrClosed` (use of anything closed),
`ErrStoreBusy` (`Store.Close` inside a call), `ErrNoCompiler` (compiling
in a build without the compiler) and `ErrTooDeep`.

How faults in wasm become traps (signal handlers, guard regions, stack
overflow) is in [traps.md](traps.md).

## Memory

```go
func (i *Instance) Memory(name string) (*Memory, error)
func (m *Memory) Data() []byte
```

`Data` returns the memory's current contents: a slice over the linear
memory itself, in native memory outside the Go heap. Writes through it are
what wasm reads, and the reverse.

- **Memories don't move.** Each linear memory reserves 4 GiB of address
  space and grows within it ([runtime.md](runtime.md)), so a slice from
  `Data` stays valid as the memory grows, but its length is the size when
  `Data` was called: call `Data` again to see the grown part
  (`TestDataSegmentAndMemoryGrow`).
- **A slice from `Data` must not be used after the store closes,** which
  frees the memory: reading it then may crash the process. `Data` itself
  returns nil on a closed store.
- **`Data` calls into the blob** (17 ns). In a host function that touches
  memory several times, call it once.
- Calling `Data` from a host function, during a call, is fine: the store is
  in use only by that goroutine.

`Limits.MemoryBytes` and `MemoryUsed` are described under
[Limits](#limits). Closing a store unmaps its memories and GC heaps,
however large they grew (`TestCloseFreesMemory`, `TestGCCyclesFreedByClose`).

## Wasm proposals

What each compiler accepts (`WithCompiler`; Cranelift is the default):

| Proposal | Cranelift | Winch |
|---|---|---|
| WebAssembly 2.0: bulk memory, reference types, multi-value, SIMD, sign extension, non-trapping float-to-int | yes | yes |
| Extended constant expressions | yes | yes |
| Multiple memories | yes | yes |
| Memory64 | yes | yes |
| Exceptions (`try_table`, `exnref`) | yes | yes |
| Tail calls | yes | no |
| Typed function references | yes | no |
| GC (structs, arrays, `anyref` and its subtypes) | yes | no |
| Relaxed SIMD | yes | no |
| Wide arithmetic | yes | no |
| Threads (shared memories, atomics) | no | no |
| Legacy exceptions (`try`/`catch`) | no | no |
| Custom page sizes | no | no |
| Stack switching | no | no |

Compiling a module that uses an unsupported proposal fails.

- **Memory64** memories have the same 4 GiB reservation as 32-bit ones and
  can't grow past it: `memory.grow` past 4 GiB returns -1.
- **Threads** are off: wasmtime is built without its `threads` feature,
  which also rejects atomic instructions on unshared memory
  (`TestRejectsAtomics`). Cranelift's arm64 atomics, without LSE, would use
  register x28, which Go's linux/arm64 signal handler reads as the current
  goroutine ([platforms.md](platforms.md)).
- **The component model** is covered in [component.md](component.md).

## Goroutines and lifetimes

| Object | Shared across goroutines? |
|---|---|
| `Engine` | yes; `Close` must not run concurrently with any other use |
| `Module` | yes: instantiate it in any number of stores at once; close it only when unused |
| `Store`, and its `Instance`s, `Func`s, `Memory`s, `Global`s, `Table`s, `Tag`s and `Ref`s | no: one goroutine at a time |
| `Caller`, a host function's stack | only during the host function |
| `Local` | yes, as a package-level variable; `Get` follows its store's rule |
| `Cache` | watigo calls its methods concurrently |

Using one store from two goroutines at once is a data race, as for most Go
types. The one thing that crosses
goroutines is cancellation, which never touches the store
([Contexts and cancellation](#contexts-and-cancellation)).

`Close` is explicit on `Engine`, `Module` and `Store`, and there are no
finalizers. A store owns everything made in it; closing it frees them, and
later use returns `ErrClosed`. Uses that race with `Close` from another
goroutine are not checked: they are data races like any other, and may
crash the process.

When guest state between calls matters, either keep a pool of instances
(each in its own store) and check one out per request, or have one
goroutine own the store while others send it work; neither needs special
API.
