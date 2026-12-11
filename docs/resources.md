# Resources

A component-model resource is an object one side implements and the other
holds handles to. In watigo, every resource Go touches is a
`component.Handle`, whoever implements it. A handle is:

- **implemented in Go**, backed by a Go value, or **implemented by a
  guest**, backed by a resource in a component instance; and
- **owned** (`own<R>`) or **borrowed** (`borrow<R>`).

The same handle type, the same calls and the same rules serve both
implementations. Generated code wraps handles in a typed struct per
resource ([witgen.md](witgen.md)); the API around them is in
[component.md](component.md).

The runtime never inspects Go values to decide whether a resource is new.
A resource exists when someone creates one: `component.NewResource` for a
Go implementation, or a guest's constructor or function for a guest's.
Passing a handle passes that same resource.

## Resource types

A resource type is a `*types.Resource`, compared by identity: two are the
same type only if they are the same pointer. Its `Name` is for printing.

**Implemented in Go.** Make the type once, as a package-level variable,
and define it in the linker for the instance that declares it:

```go
var fileType = &types.Resource{Name: "file"}

err := linker.DefineResource("acme:fs/files", fileType)
```

The type is registered process-wide the first time it is defined or
passed, and stays registered for the life of the program, as Go types do.
A program that makes resource types per request grows that registry
without bound; it holds at most 2^30 types.

**Implemented by a guest.** A component's resource types belong to the
`InstancePre`:

- `InstancePre.Resource(iface, name)` returns the type of a resource the
  component exports. Every instance of one `InstancePre` reports the same
  type, and two `InstancePre`s of the same component report different ones.
- `Instance.Resource(iface, name)` returns the same type, from an instance.
- If the component re-exports a resource Go implements, both return the Go
  type.

wasmtime still keeps instances apart at run time: each instance implements
its resources on its own, and a handle goes back only to the instance it
came from. `Handle.Instance()` says which instance that is.

## Handles

```go
func NewResource(t *types.Resource, impl any) Handle

func (h Handle) IsZero() bool
func (h Handle) Type() *types.Resource
func (h Handle) Impl() any               // the Go implementation; nil for a guest's
func (h Handle) Instance() *Instance     // the implementing instance; nil for Go's
func (h Handle) Borrowed() bool
func (h Handle) Close(ctx context.Context) error
```

A `Handle` is a small value, passed and stored by value:
- Copies are the same handle and share its state: closing or moving one
  closes or moves them all.
- `==` reports whether two are the same handle.
- The zero `Handle` is no handle. Its methods return zero values, `Close`
  does nothing, and passing it into a call fails. A `Reader` that fails to
  read a handle returns it.

`NewResource` takes no store: an implementation may create resources in
code that has none. The handle is bound to a store the first time it is
passed into a call, and can't be passed to another store's calls while it
is bound.

A Go implementation that needs to know when its resource is dropped
implements `component.Dropper`:

```go
type Dropper interface{ Drop() }
```

### Rules

| Event | Effect on the handle |
|---|---|
| Passed as `own` into a call | Moved: the callee owns the resource, and later uses of the handle fail with `ErrMoved`. The move happens when the call reaches the guest. If the call fails first (an argument that doesn't encode, a context already done, or a guest destructor of an [unread handle](#unread-handles), which runs at the start of the call, trapping) or the frame is never called, the handle is still the caller's. |
| Passed as `borrow` into a call | Lent for the call; the caller keeps it. |
| Received as `own` | Go owns it, and must `Close` it or pass it on. |
| Received as `borrow` | Valid until the host call it was passed to returns; later uses fail with `ErrBorrowExpired`. It can't be passed as an own. |
| `Close` of an owned handle | Go implementation: its `Drop` runs, if it has one. Guest implementation: the guest's destructor runs, under `ctx`, as a call into the instance. |
| `Close` of a borrow | Ends it early. |
| `Close` of a closed handle | Nothing. |
| `Store.Close` | See [Closing a store](#closing-a-store). |

Checks Go makes before a call, each failing only that call:

| Error | Cause |
|---|---|
| `ErrMoved` | the handle was passed as an own already |
| `ErrBorrowExpired` | a borrow used after its host call returned |
| `watigo.ErrClosed` | the handle, or its store, is closed |
| `ErrLent` | a Go resource closed, or passed as an own, while it is lent to a call in progress |
| "belongs to another store" | the handle is bound to another store |
| "a borrowed handle can't be passed as an own" | |
| "the zero Handle passed as a resource" | |

An own handle is read once: reading the same own value twice (with
`Reader.Own`, or a decoder) fails the second time, rather than making two
owners.

### Lending Go resources

A Go resource passed as a borrow into an export call is lent until the call
returns. Meanwhile, from a host function the call reaches:

- closing it, or passing it as an own, fails with `ErrLent`;
- a guest dropping its own handle to it traps the guest.

Lends of guest resources are wasmtime's to track.

### Unread handles

Own handles that a call hands Go and Go never reads are dropped, so that
an ignored result, a list read in part or an error path doesn't leak:

- **A host function's arguments**: when it returns.
- **An export's results**: at the next call at the same depth, when
  `Func.Begin` reuses the frame.

A Go implementation's `Drop` runs then. A guest's destructor runs at the
start of the store's next export call, under that call's context; if it
traps, that call fails with the trap.

## Closing a store

`Store.Close` frees the store's instances and resource tables:

- **Guest-implemented handles** become invalid: their uses return
  `watigo.ErrClosed`.
- **Go resources the store's guests own** are dropped: their `Drop`
  methods run once the store is freed. A `Drop` that calls into the store
  gets `watigo.ErrClosed`; one that closes it gets nil.
- **Go resources Go owns** don't depend on the store. They are detached
  from it and stay usable, in another store too.

## Drop and panics

`Drop` runs on whatever goroutine drops the resource: inside a guest's call
when the guest drops it, inside `Func.Begin`, `Handle.Close` or
`Store.Close` otherwise. Several drops at once all run even if one panics.
Then the first panic goes on: inside a guest's call it traps the call;
elsewhere it propagates to the caller of `Begin`, `Close` or `Store.Close`.
A store whose `Close` panicked this way is closed; closing it again does
nothing.

## Wrong resources

Every implementation of an interface has its own resource types. A
program can hold files from several implementations of `files`, all
`*files.File` in generated code, but each goes back only to the
implementation it came from:

```go
goFile := files.NewFile(&osFile{f}) // Go implements files
compFile, err := comp.Open(ctx, "a.txt") // a component implements files

comp.Stat(ctx, compFile) // fine
comp.Stat(ctx, goFile)   // compiles; fails with "mismatched resource types"
```

The runtime checks a handle's type as it lowers it, inside wasmtime's
call, and wasmtime marks the store trapped after any call that fails
there. So passing a handle of the wrong type, or a guest's handle to an
instance other than its own, breaks the store, not just the call. Go
doesn't check types before the call: it is a programming error.

## Patterns

- **Returning a held handle as an own gives it away.** A host function that
  caches a handle and returns it as an own from two calls hands it over the
  first time; the second fails with `ErrMoved`, which traps the guest.
  Create a new resource each time, or pass a borrow.
- **Closing a guest handle is a call** into the instance (its destructor),
  so it takes a context, and works from inside a host function too.

## Limits

`watigo.Limits.Handles` (`watigo.WithLimits` at `NewStore`) caps the
handles a store's instances hold at once, in all their tables: owned and
borrowed, to resources Go or guests implement. Making one past the limit
fails, which traps the guest. It bounds what a program can make the host
hold through handles, such as WASI streams and HTTP fields. A table never
shrinks, so the count is the most held at once until the store closes. The
default, `watigo.DefaultHandles`, is wasmtime's: 100,000.

## How handles are represented

A handle is one 64-bit tape slot:

- **Implemented in Go**: the resource's index in the store's table of Go
  implementations, and the type's process-wide id. The type is registered
  with wasmtime as a host-defined resource type carrying that id, and a
  guest dropping a handle to one calls back into Go to run `Drop`.
- **Implemented by a guest**: the store's number for the resource type,
  and the index of the handle in a per-store table of wasmtime
  `ResourceAny` values. A borrow passed to a host function carries its rep
  instead, as wasmtime does, valid until the host function returns.

wasmtime's `ResourceType::as_host_dynamic` is private; the runtime's
wasmtime patch (`blob/patches/wasmtime-51-component-raw.patch`, see
[development.md](development.md)) makes it public, so that the runtime can
tell a Go type from a guest's when it lifts a handle.

## Resources in reflective binding

In functions bound with `Bind` and `Define`, an `own<R>` or `borrow<R>` is a
`component.Handle`, or a type registered with `RegisterHandle`, such as a
generated resource type. The function's WIT type says whether it is an own
or a borrow, and the handle says who implements it.
