# The component-model API

Package `component` runs WebAssembly components: it compiles them, links
their imports to Go, instantiates them in a `watigo.Store`, and calls their
exports. Package `component/types` describes component-model types as plain
data. Resources have their own doc, [resources.md](resources.md), and
generated bindings theirs, [witgen.md](witgen.md). Engines, stores, `Local`,
contexts and nesting are in [core.md](core.md); compiling and the compile
cache in [compilation.md](compilation.md).

There are three ways to call a component's exports and to implement its
imports in Go. All three use the same runtime path and the same rules for
Go values:

| | Calling exports | Implementing imports | Speed |
|---|---|---|---|
| Code generated from WIT by `cmd/witgen` ([witgen.md](witgen.md)) | typed methods | an `Impl` interface | fastest; built on the call API |
| The call API | `Func.Begin`, `Frame`, `Writer`, `Reader` | `HostFunc`, `HostCall` | as fast as generated code; written by hand |
| Reflection | `Bind` | `Define` | slower; any Go function that follows the mapping rules |

## Packages

| Package | Contents |
|---|---|
| `component` | `Component`, `Linker`, `InstancePre`, `Instance`, `Func`, `FuncIndex`, `Handle`; the call API (`Frame`, `HostCall`, `Writer`, `Reader`, `Layout`); the values Go has no type for (`Option`, `Result`, `Variant`, `Error`); reflective binding (`Bind`, `Define`, `RegisterVariant`, `RegisterHandle`) |
| `component/types` | type descriptions: `Primitive`, `List`, `Option`, `Result`, `Tuple`, `Record`, `Variant`, `Enum`, `Flags`, `Own`, `Borrow`, `Resource`, `Func`; `Equal`, `EqualFunc` |

Generated bindings import both. Programs that use generated bindings mostly
need `watigo` and `component` only to compile and instantiate.

## From bytes to a call

```go
engine, err := watigo.NewEngine()
c, err := component.Compile(engine, wasm) // or component.Deserialize
defer c.Close()

linker := component.NewLinker(engine)
defer linker.Close()
// Define the imports: generated Define, component.Define, Linker.DefineFunc,
// Linker.DefineResource, Linker.DefineModule.

pre, err := linker.InstantiatePre(c) // checks and resolves the imports, once
defer pre.Close()

store := watigo.NewStore(engine)
defer store.Close()
inst, err := pre.Instantiate(ctx, store)
// Call the exports: generated Bind, component.Bind, or Instance.Func and the
// call API.
```

- **`Compile(e, wasm)`** compiles a component in the binary format.
  `Precompile(e, wasm)` produces an artifact and `Deserialize(e, b)` loads
  one. Both `Compile` and `Precompile` need the compiler, or an engine
  cache that already has the artifact ([compilation.md](compilation.md)).
- **`NewLinker(e)`** holds what components import:
  - `DefineFunc(iface, name, t, fn)`: a host function written with the
    call API;
  - `Define(l, iface, name, t, fn)`: any Go function, by reflection;
  - `DefineResource(iface, t)`: a resource type implemented in Go
    ([resources.md](resources.md));
  - `DefineModule(iface, name, m)`: a core module, for components that
    import their core modules rather than embedding them. The linker keeps
    the module, so `m` may be closed afterwards.

  `iface` is the instance name, such as `"wasi:io/streams@0.2.0"`, or `""`
  for the component's root.
- **`InstantiatePre(c)`** type-checks the component's imports against the
  linker and resolves them, once. It fails if an import is missing or has
  another type.
- **`InstancePre.Instantiate(ctx, s)`** creates an instance in a store,
  running its start functions under `ctx`.
- **`Linker.Instantiate(ctx, s, c)`** is `InstantiatePre` followed by
  `Instantiate`. It is for a component instantiated once: it repeats the
  checks, and the per-component setup of every host function, each time.

Imports can only be satisfied from Go: host functions, Go-implemented
resources and core modules. One component's exports can't be linked to
another component's imports.

## Sharing across goroutines

A store runs one call at a time; separate stores run in parallel. The
expensive objects are shared, and each unit of concurrent work gets its own
store:

| Object | Made | Shared across goroutines |
|---|---|---|
| `watigo.Engine` | once per configuration | yes |
| `Component` | once: compiled, or deserialized | yes |
| `Linker` | once, with the host functions | yes: it locks its definitions |
| `InstancePre` | once per linker and component | yes |
| `FuncIndex`, functions from `Bind`, generated `*Pre` | once per `InstancePre` | yes |
| `watigo.Store`, `Instance`, `Func`, `Frame`, `Handle`, generated `*Instance` | per request or per goroutine | no |

A component, its linkers and its stores must all be made from the same
engine: the cross-engine case is an error. Each `Component` holds its own
copy of the compiled code, about the size of its precompiled artifact, so
load a component once and share it, rather than once per store or per
engine (see [core.md](core.md#engine)).

Everything that belongs to a store, its instances, functions, frames and
handles included, is for one goroutine at a time. Using a store from two
goroutines at once is a data race.

`examples/instances` serves concurrent requests this way: one
`InstancePre`, and a store and instance per request, with the request's
host state in a `watigo.Local` given to the store by `watigo.WithLocal`.
When a guest's state must outlive a request, either keep a pool of
instances, or give one goroutine the store and send it work.

### Pre-instantiation

An `InstancePre` is a component with its imports checked and resolved
against a linker. Changing the linker later doesn't affect it.

- **`InstancePre.Func(iface, name)`** looks up and types an export once,
  returning a `*FuncIndex`. A `FuncIndex` is plain data: a copy of
  wasmtime's export index, which names its component. It needs no closing.
  Its `Type()` is the export's type, and `Check(t)` compares that with a
  `*types.Func`.
- **`Instance.FuncAt(x)`** is that function in one instance, without a
  lookup by name. An index from another component panics.
- **`Instance.Func(iface, name)`** looks up by name in one instance.
- **`InstancePre.Bindings(key, bind)`** and **`Instance.Bindings(key,
  bind)`** cache a value per key, once per pre (safely across goroutines)
  and once per instance. Generated code keeps its lookups there.

Host functions are reference-counted: the linker, each `InstancePre` made
from it and each store instantiated from those hold the host functions they
can call. A linker can be closed as soon as its pre-instantiations are
made.

One request's setup, on an Apple M4 Pro (darwin/arm64): a new store, an
instance of the test component, its eight exports bound, and `Close`
(`BenchmarkInstantiate` in `component/lifetime_test.go`):

| | per request | allocs |
|---|---|---|
| `Linker.Instantiate` and `Instance.Func` by name | 22 µs | 204 |
| `InstancePre.Instantiate` and `FuncAt` | 14 µs | 32 |

## Lifetimes

Everything is closed explicitly; there are no finalizers. Use after
`Close` returns `watigo.ErrClosed`.

| Object | `Close` | What outlives it |
|---|---|---|
| `Component` | frees the compiled code | its pre-instantiations and instances |
| `Linker` | frees the definitions | its pre-instantiations, and the host functions they use |
| `InstancePre` | no more instances from it | its instances; its `Func` and `Resource` lookups work while they exist |
| `watigo.Store` | frees its instances, functions, frames, resource tables and handles | Go-implemented resources that Go owns ([resources.md](resources.md)) |

- An `Instance` has no `Close`: it belongs to its store until the store
  closes. So does every `Func` from `Instance.Func` and `FuncAt`: each call
  makes another. In a long-lived store, look functions up once per
  instance, as generated `Bind` and reflective `Bind` do.
- `Store.Close` inside a host function returns `watigo.ErrStoreBusy`.
- A frame's results are valid until the next call at the same depth (see
  [the call API](#the-call-api)).

## Types

`component/types` describes types as plain data. Composite types are
structs, built with literals:

```go
file := &types.Resource{Name: "file"}

stat := types.Record{Name: "stat", Fields: []types.Field{
	{Name: "size", Type: types.U64},
	{Name: "name", Type: types.String},
}}

openType := &types.Func{
	Params: []types.Param{{Name: "path", Type: types.String}},
	Result: types.Result{Ok: types.Own{Resource: file}, Err: types.String},
}
statType := &types.Func{
	Params: []types.Param{{Name: "f", Type: types.Borrow{Resource: file}}},
	Result: stat,
}
```

- A function has at most one result (`Result`, nil for none). `Result`'s
  `Ok` and `Err` and a variant `Case`'s `Type` are nil for no payload.
- Every type prints as WIT (`String`). Records, variants, enums and flags
  carry an optional name, for printing.
- A `*types.Resource` is a resource type by identity: two are the same type
  only if they are the same pointer. Its `Name` is for printing.
- The runtime copies what it needs when it is handed a type, so changing a
  type value afterwards has no effect.
- `types.Equal` compares structurally, ignoring the names of records,
  variants, enums and flags, and resources by identity. `types.EqualFunc`
  compares function types, parameter names included.

**How types are checked:**
- **Imports** (`DefineFunc`, `Define`, generated `Define`): at
  `InstantiatePre`, wasmtime type-checks each import against the Go
  definition's type, including its parameter, field, case and flag names,
  and which Go resource type each `own` and `borrow` is.
- **Exports**: `FuncIndex.Check` and `Func.Check` compare an export's type
  with a `*types.Func`, without the resource types of handles; those are
  checked when a handle is passed. Generated `NewPre` and reflective `Bind`
  check once, when they bind.
- An export's `Type()` has handles whose `Resource` is the Go type for
  resources implemented in Go, and nil for ones a guest implements.

Not supported: async functions, and values of types other than those
above, such as `stream`, `future` and `error-context`.

## Calls

Every call into a component takes a `context.Context`. If it ends, the call
traps with `watigo.TrapInterrupt`. Host functions get the context of the
call that reached them, as their first parameter. Host functions may call back into their store: the calls nest
([core.md](core.md)).

**Errors:**
- A host function that panics traps the guest. The call into the guest
  returns a `*watigo.Trap` with `Code == watigo.TrapHostPanic`, the panic
  value in `Panic`, and its stack in `Stack`.
- A host function that returns an error traps the guest too; the call into
  the guest returns an error that `errors.Is` matches against it.
- **A call that fails inside wasmtime leaves the store unusable**: every
  later call into any of its instances fails. That includes traps, host
  function errors and panics, and values the runtime rejects while
  lowering them: a string that isn't valid UTF-8, an invalid `char`, a
  variant case out of range, a handle of the wrong resource type
  or from another instance. Make a new store to go on.
- Errors found in Go before the call leave the store usable: a moved,
  expired or closed handle, a context already done, an enum case or flags
  out of range (generated code and reflective binding both check them),
  and the values reflective binding checks while encoding (an enum name
  that isn't a case, a `char` that isn't a Unicode scalar value).

**Hostcall fuel.** A guest can hand Go many references to the same memory
at no cost to itself, such as a `list<string>` of a million references to
one string. `SetHostcallFuel(s, n)` bounds the bytes of strings and lists
one call may lift out of an instance in `s`: a host function's arguments,
or an export's results. Every reference counts. A call over the limit traps
before anything is copied. The default is wasmtime's, 128 MiB.

## The call API

The call API writes and reads values in order on a *tape*, a buffer of
64-bit slots the runtime converts to and from the canonical ABI. It does no
reflection and no allocation, other than the Go copies of strings and lists
a call returns. Generated code is written in it.

### Calling an export

```go
x, err := pre.Func("watigo:test/api", "add") // once per InstancePre
f := inst.FuncAt(x)                          // once per instance

fr, err := f.Begin()
w := fr.Args()
w.U32(1)
w.U32(2)
if err := fr.Call(ctx); err != nil {
	return err
}
r := fr.Results()
sum := r.U32()
```

- **`Func.Begin`** returns the store's `Frame` for the current nesting
  depth. A store has one frame per depth, reused by every call at that
  depth, so a frame and its results are valid until the next call at the
  same depth: the store's next call, or, inside a host function, that host
  function's next call.
- **`Frame.Args`** returns a `Writer`, **`Frame.Call(ctx)`** runs the call,
  and **`Frame.Results`** returns a `Reader`.
- `Call` returns the first error a writer recorded, such as a moved handle,
  without calling.
- Strings and lists that a call returns are copied out of the instance into
  Go memory before the guest's post-return function runs. A string or slice
  read from the results stays valid after the frame is reused.

### Implementing an import

```go
addOne := &types.Func{
	Params: []types.Param{{Name: "x", Type: types.U32}},
	Result: types.U32,
}
err := linker.DefineFunc("watigo:test/host", "add-one", addOne, func(ctx context.Context, h *component.HostCall) error {
	r := h.Args()
	x := r.U32()
	if err := r.Err(); err != nil {
		return err
	}
	w := h.Results()
	w.U32(x + 1)
	return w.Err()
})
```

- `ctx` is the context of the call into the guest. A `HostCall` is valid
  only during the call; `HostCall.Store` is the calling store.
- **Read every argument before calling back into the instance.** Strings
  and lists in a host function's arguments stay in the instance's memory
  until they are read, and reading copies them. A call back into the
  instance can run guest code that changes those bytes, and a read after
  it, or a second read of the same argument, sees what is there then.
  Generated code and `Define` read all arguments first.
- Own handles in the arguments that the host function doesn't read are
  dropped when it returns ([resources.md](resources.md)).

### Writers and readers

`Writer` and `Reader` have one method per kind of value: `Bool`, `S8` to
`U64`, `F32`, `F64`, `Char`, `String`, `Own`, `Borrow`. They are small
values: keep one in a local.

- **A borrow's implementation**: `r.BorrowImpl()` reads a borrow and
  returns its Go implementation (nil for a guest's) without making a
  `Handle`, which `Borrow` allocates. Generated bindings read a method's
  `self` this way.
- **Number lists** (`list<T>` of an integer or float type):
  `component.PutSlice(&w, xs)` and `component.Slice[T](&r)`. They are
  functions, since Go methods can't have type parameters. `PutSlice` passes
  `xs` itself, so it must not change until the call returns. `Slice` of an
  export's results shares the frame's copy; of a host function's
  arguments, it copies.
- **Other lists**: `ew := w.List(layout, n)` returns a writer for the `n`
  elements, each of `layout`. `n, er := r.List(layout)` returns the count
  and a reader for the elements.
- **Variants, options and results**: `w.Case(layout, tag)`, the payload if
  any, then `w.EndCase(layout, tag)`, which skips the slots of larger
  cases. Reading mirrors it: `tag := r.Case(layout)`, the payload, then
  `r.EndCase(layout, tag)`. An option's tags are 0 for none and 1 for some;
  a result's, 0 for ok and 1 for err.
- **Records and tuples** are their fields in order. An enum is its case's
  index and flags their bits (one slot per 64 flags): written with
  `w.Enum(v, n)` and `w.Flags(v, n)`, which fail the call before it runs
  if `v` isn't one of the `n` cases or sets a flag past the `n`th, and read
  with `U32` and `U64`.

A `Layout` is how many slots a type and each of its cases take. Make one
per type at init with `component.LayoutOf(t)`, which panics on an invalid
type:

```go
var optString = component.LayoutOf(types.Option{Elem: types.String})

r := fr.Results()
var s component.Option[string]
tag := r.Case(optString)
if tag == 1 {
	s = component.Some(r.String())
}
r.EndCase(optString, tag)
```

The cursors don't check bounds: a tape has exactly the slots of the
function's type, and the code writing and reading it must follow that type
exactly. Generated code does, and its types are checked against the
component's when it binds. Hand-written code that writes more or fewer
values than the type has corrupts the call.

Errors are recorded rather than returned per value. A writer records a
handle that can't be passed, and `Fail(err)` records any other; `Call`
returns the first without calling, and a host function's results fail the
host call. A reader records its errors (an own handle read twice, a borrow
outside a host call), and `Err` returns the first.

## Go values

One set of rules maps component-model types to Go types. Generated code
follows them, and so do the functions bound by reflection: a hand-written
function with a generated method's signature binds to the same component
function.

| WIT | Go types that map | Decoded into `any` as |
|---|---|---|
| `bool` | `bool` | `bool` |
| `s8` … `u64`, `f32`, `f64` | exactly the matching kind: `int8` … `uint64`, `float32`, `float64`, or a named type of that kind; `int` never matches `s32` | the plain type |
| `char` | `rune` (any `int32` kind) | `rune` |
| `string` | `string` | `string` |
| `list<T>` | `[]E`, for any `E` that maps to `T` | `[]D`, `D` being `T`'s default |
| `tuple<…>` | a struct with one exported field per element, by position; generated code uses `struct{ F0 T0; F1 T1 }`. A function's tuple result is several Go results | `struct{ F0 D0; F1 D1 }`, made with `reflect.StructOf` |
| `record` | a struct whose exported fields match by name (`file-size` matches `FileSize`; a `wit:"…"` tag overrides), or a map with string keys | `map[string]any` |
| `enum` | an integer type (the case's index), or `string` (its name) | `string` |
| `flags` | an unsigned integer type with a bit per flag (bit *i* is flag *i*), or `[]string` | `[]string` |
| `variant` | an interface registered with `RegisterVariant`, or `component.Variant` | `component.Variant` |
| `option<T>` | `component.Option[E]` | `component.Option[any]` |
| `result<T, E>` | `component.Result[T', E']`, with `struct{}` for a case without a payload. A function's result has its own shapes, below | `component.Result[any, any]` |
| `own<R>`, `borrow<R>` | `component.Handle`, or a type registered with `RegisterHandle`, such as a generated resource type | `component.Handle` |
| any type | `any`: encoded by the value's dynamic type | — |

- Encoding accepts anything that maps, including an `any` holding a
  mappable value at any depth. Decoding produces the declared type, or the
  default for `any`.
- A record struct may have more fields than the record; every record field
  must be found. A map must have a key for every field.
- Decoding an enum into an integer type requires one that holds every
  case's index. Encoding checks the index or name is a case.
- Flags beyond 64 need `[]string` in reflective binding; generated code
  doesn't support them.
- Go can't instantiate a generic type at run time, so the default inside an
  option or result is `any`: `list<option<u32>>` decodes into `any` as
  `[]component.Option[any]`. Declaring the type gives the typed form.

### Option, Result, Variant, Error

```go
type Option[T any] struct {
	Some bool // tells an empty option from one holding T's zero value
	Val  T
}
func Some[T any](v T) Option[T]
func None[T any]() Option[T]

type Result[T, E any] struct {
	IsErr bool
	Ok    T
	Err   E
}
func ResultOK[E, T any](v T) Result[T, E]    // ResultOK[MyError](v)
func ResultError[T, E any](e E) Result[T, E] // ResultError[uint32](e)

type Variant struct {
	Case  string
	Value any // nil if the case has no payload
}

type Error[E any] struct{ Value E } // implements error
```

- `option<option<T>>` is `Option[Option[T]]`: `Some` keeps the levels
  apart.
- In a `Result`, `IsErr` says which case it is, and the other case's value
  is ignored. `ResultOK` and `ResultError` take the type Go can't infer
  first. For a variant `E`, name both types, `ResultError[T, E](e)`:
  otherwise `E` is inferred as the case's struct type, not the variant's
  interface. An untyped constant needs both too: `ResultOK[E, uint64](0)`.

### Variants

A variant's Go type is an interface with one wrapper struct per case, in
the variant's case order. A wrapper has one exported field, the payload, or
none:

```go
type Shape interface{ isShape() }
type ShapeCircle struct{ Value float64 }
type ShapeRect struct{ Value Point }
type ShapeNone struct{}

func init() { component.RegisterVariant[Shape](ShapeCircle{}, ShapeRect{}, ShapeNone{}) }
```

- Wrappers, rather than the payload types, because two cases can carry the
  same type: `variant v { a(point), b(point) }`.
- Registration exists because reflection can't list the types that
  implement an interface. Generated code registers its variants; a
  hand-written variant interface calls `RegisterVariant` itself, at init.
- A nil interface value, or a type not registered as one of its cases,
  fails to encode.
- Without a registered interface, a variant is a `component.Variant`, its
  case's name and payload.

`RegisterHandle(wrap, unwrap)` does the same for a type that wraps a
`Handle`, so that it stands for `own` and `borrow` in bound functions.
Generated resource types are registered.

### Function shapes

**Calling an export** with `Bind`, or through generated code:

```go
func(context.Context, *component.Instance, P1, …, Pn) (R1, …, Rm, error)
```

(Generated methods are on the bindings, so they take no `*Instance`.)

- The results are none, the function's result, or the elements of a tuple
  result.
- The error is a trap, a closed store, a handle that can't be passed, or,
  for a `result<T, E>`, the err case.
- For a `result<T, E>`, the results are `T`'s (or its tuple's elements),
  and the err case is the error:
  - `result<_, E>` is just `error`, and a bare `result` too.
  - Generated code returns `E` itself if it is a record, enum or variant
    that the WIT uses as an error type: the generator gives those an
    `Error` method. Any other `E` is a `component.Error[E]`, and an err case
    with no payload a `component.Error[struct{}]`.
  - `Bind` can't instantiate `Error[E]` for a Go type it finds at run time.
    It returns `Error[D]`, `D` being `E`'s default Go type, for the defaults
    that are fixed types: scalars, `string`, `[]string`, `map[string]any`,
    `Variant`, `Option[any]`, `Result[any, any]`, `Handle`. Lists and
    tuples come back as `Error[any]`. So an err case that generated code
    returns as an enum type comes back from `Bind` as an `Error[string]`.
  - `errors.As` tells the err case from a trap or a runtime error.

**Implementing an import** with `Define`:

```go
func([context.Context,] [*watigo.Store,] P1, …, Pn) (R1, …, Rm[, error])
```

- The optional first parameters receive the call's context and the calling
  store.
- A `result<T, E>` is returned as a `component.Result`, which says which
  case it is:

  | WIT | Go |
  |---|---|
  | `result<T, E>` | `Result[T, E]` |
  | `result<T>` | `Result[T, struct{}]` |
  | `result<_, E>` | `Result[struct{}, E]` |
  | `result` | `bool`, true for ok |

- A trailing `error` is optional. A non-nil error traps the guest, as a
  panic does. There is no way to return the err case other than the
  `Result`, so a Go error is never mistaken for one.
- Generated `Impl` methods have the same shape, with the context always
  first, and no error result: they panic to trap.

## Binding with reflection

```go
func Bind[F any](pre *InstancePre, iface, name string) (F, error)
func Define(l *Linker, iface, name string, t *types.Func, fn any) error
```

`Bind` binds an export to a Go function type, once per `InstancePre`; the
function it returns works with every instance of `pre`, and can be shared
across goroutines. `Define` defines an import as a Go function, with the
WIT type it is given. Both check the Go function against the type once,
and build its codecs then; mismatches are errors there, not at a call.

```go
add, err := component.Bind[func(context.Context, *component.Instance, uint32, uint32) (uint32, error)](pre, "watigo:test/api", "add")
n, err := add(ctx, inst, 1, 2)

logType := &types.Func{Params: []types.Param{
	{Name: "level", Type: types.Enum{Name: "level", Cases: []string{"debug", "info", "warn"}}},
	{Name: "msg", Type: types.String},
}}
err = component.Define(linker, "example:plugin/host", "log", logType, func(level, msg string) {
	fmt.Printf("[%s] %s\n", level, msg)
})
```

A Go signature doesn't determine a WIT type (a `string` may be a `string`
or an enum, an `int32` an `s32` or a `char`), which is why `Bind` takes the
type from the export, and `Define` takes it as an argument.

**Fully dynamic.** `F` may be `func(context.Context, *Instance, ...any)
(any, error)`: arguments are encoded by their dynamic types, and the result
decodes to its default Go type (nil for no result). A `Define` function may
take `...any` after the optional context and store, for all the
parameters, decoded to their default types, and return an `any` (nil for
no result), or a `Result[any, any]` for a result, and an `error`.
`examples/dynamic` shows both.

**Why reflection on every call.** One `Bind` and one `Define` for every
signature means the function arrives as `any` or as a type parameter `F`,
and Go can't take `F` apart into its parameter types to call typed code per
arity. A numbered family (`Define2[A, B, R]` and so on) would avoid
`reflect.Value.Call`, at the cost of dozens of public names, and still
wouldn't reach generated code's speed. The generator is the fast path.

Measured on an Apple M4 Pro, per call after binding
(`BenchmarkGenerated` in `internal/gentest`, `BenchmarkBind` and
`BenchmarkComponent` in `component`):

| | generated | `Bind` / `Define` | `...any` |
|---|---|---|---|
| `add(u32, u32) -> u32` | 57 ns, 0 allocs | 239 ns, 6 allocs | 329 ns, 9 allocs |
| `greet(string) -> string` | 195 ns, 1 alloc | 375 ns, 6 allocs | 448 ns, 10 allocs |
| `transform(point, s32) -> point`, which calls a host function | 167 ns, 0 allocs | 570 ns, 11 allocs | — |
| one host call, `add-one(u32) -> u32` | 47 ns, 0 allocs | 168 ns, 4 allocs | 277 ns |

## Hazards and limits

- A call that fails inside wasmtime, a trap included, leaves the whole
  store unusable ([Calls](#calls)).
- Strings passed in must be valid UTF-8.
- Each `Instance.Func` and `FuncAt` call makes a `Func` the store keeps
  until it closes.
- The call API's cursors are unchecked: hand-written code must follow the
  function's type exactly.
- `Writer.String`, `PutSlice` and list arguments point at Go memory, which
  must not change until the call returns. How that memory is kept in place
  for native code is in [runtime.md](runtime.md).
- A host function's string and list arguments are read from the instance's
  memory when read, not when the call is made.
- Not supported: async functions; `stream`, `future` and `error-context`;
  linking one component's exports to another's imports.
