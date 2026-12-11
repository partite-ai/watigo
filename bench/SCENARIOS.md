# Benchmark scenarios

Every runtime implements the same scenarios against the same guest
components, so their numbers can be compared row by row. The guests are in
`internal/testdata` (built from `tools/*`):

| Guest | WIT | Built from |
|---|---|---|
| `guest.wasm` | `tools/testcomp/wit` (world `watigo:test/guest`) | `tools/testcomp` |
| `resguest.wasm` | `tools/rescomp/wit` (world `watigo:res/res`) | `tools/rescomp` |
| `httpproxy.wasm` | `wasi:http/proxy@0.2.12` | `tools/httpcomp` |
| `wasicmd.wasm` | `wasi:cli/command` | `tools/wasicomp` |

Each runtime compiles each guest and instantiates it once, outside the
timed loop, except where a scenario says otherwise. Every scenario checks
its result at least once, so a broken implementation fails instead of
reporting a number.

## Output

Each harness prints Go benchmark lines, one per scenario and run:

    Benchmark<Runtime>/<scenario>-<procs>   <N>   <ns> ns/op   <allocs> allocs/op

`<Runtime>` is `Watigo`, `Native` (stock wasmtime, default
configuration) or `NativeWatigoConfig` (stock wasmtime configured like
watigo's engine). `allocs/op` is heap allocations per operation (Go: the
testing package's count; Rust: a counting global allocator). A scenario a
runtime can't run is left out, and the harness says why on stderr.

## Host functions

`watigo:test/host`:

- `log(msg)`: does nothing.
- `scale(p, k)`: returns `{x: p.x*k, y: p.y*k}`.
- `add-one(x)`: returns `x+1`.
- `echo`, `echo-mixed`, `echo-scalars`: return their arguments.
- `take-strings(s)`: returns the sum of the strings' lengths.

`watigo:res/host`:

- `resource counter`: holds a u32. `constructor(start)`, `add(n)` adds n and
  returns the new value, `get()` returns it. Dropping it does nothing.
- `make-counter(start)`: a new counter.
- `parse(s)`: the decimal number, or `err(s)`.
- `check(ok)`: `ok` or `err`.

## Scenarios

One operation is one call of the export, unless noted.

| Scenario | Guest | Operation | Check |
|---|---|---|---|
| `add` | guest | `api.add(1, 2)` | 3 |
| `greet` | guest | `api.greet("go")` | `"hello, go!"` |
| `transform` | guest | `api.transform({x: 1, y: 2}, 3)`: one host call to `scale` | `{x: 3, y: 6}` |
| `host-call` | guest | `api.call-add-one(100)`: 100 host calls to `add-one`. Also report `ns/hostcall` (ns/op ÷ 100) | 100 |
| `sum-list` | guest | `api.sum(xs)`, xs = `[0, 1, ..., 999]` (1000 u32s), built once | 499500 |
| `echo-bytes` | guest | `api.echo-bytes(b)`, b = 4096 bytes `i % 251`, built once | equal to b |
| `echo` | guest | `api.echo(v)` with `v` below, built once | equal to v |
| `bump` | resguest | `api.bump(borrow c, 1)`, `c` a host counter made once: two host method calls and a `get` | grows by 2 per call |
| `acc-push` | resguest | `a.push(1)` on one guest `acc` made once with `acc(0)` | `a.total()` = N after the loop |
| `acc-lifecycle` | resguest | `acc(0)` constructor, then drop the handle | `api.live()` = 0 after the loop |
| `http-echo` | httpproxy | One request: new store, instantiate, `POST /echo` with body `hello` and header `x-in: v`, read the whole response | status 200, body `HELLO` |
| `command` | wasicmd | One run: new store with args `["wasicmd", "hello"]` and stdout in memory, instantiate, run | exit 0, stdout `hello from wasi\n` |

The `echo` value (`watigo:test/host.everything`):

    a: true, b: -8, c: 200, d: -1600, e: 60000, f: -320000, g: 4000000000,
    h: -(1 << 40), i: 1 << 63, j: 1.5, k: -2.25, l: 'é', m: "everything",
    n: [{x: 1, y: 2}, {x: -3, y: 4}], o: ["x", "", "zz"],
    p: some({x: 5, y: 6}), q: err("bad"), r: {w0, w2, w31},
    s: (9, "nine"), t: c("payload"), u: [[1, -2], [], [3]]

## Engine configuration

- **Watigo**: its default engine (`watigo.NewEngine()`): Cranelift, the
  host's CPU features, epochs on, signals-based traps, so a 4 GiB
  reservation per memory and no bounds checks.
- **Native**: wasmtime's default cargo features and `Config::new()`.
- **NativeWatigoConfig**: watigo's cargo features (`runtime`, `cranelift`,
  `component-model`, `gc`, `gc-drc`, plus `async` for wasmtime-wasi-http; no
  `component-model-async`) and its engine configuration:
  `signals_based_traps(true)`, `memory_reservation(1 << 32)`,
  `memory_guard_size(32 << 20)`, `memory_reservation_for_growth(0)`,
  `memory_may_move(false)`, `memory_init_cow(false)`,
  `epoch_interruption(true)` (with a deadline far away), `wasm_gc(true)`,
  `wasm_exceptions(true)`, the deferred reference counting collector,
  `wasm_stack_switching(false)`, `cranelift_opt_level(Speed)`.
