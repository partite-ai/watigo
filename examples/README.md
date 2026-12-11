# Examples

Each example is a program; run it from the repository root:

```sh
go run ./examples/core
```

They compile wasm when they start, which needs the compiler: they don't
work with `-tags watigo_nocompiler`, which leaves it out. Such a build runs
only precompiled code: see `component.Precompile` and
`component.Deserialize`.

| Example | Shows |
|---|---|
| [core](core) | A core wasm module: calling its exports, passing a string through its memory, implementing its import, and handling a trap. |
| [component](component) | A component, through Go bindings generated from its WIT: implementing the interface it imports as a Go type, and calling the one it exports as Go methods. |
| [dynamic](dynamic) | The same component without generated code: imports as plain Go functions (`component.Define`), exports bound to Go function types (`component.Bind`), and values of types known only at run time. |
| [instances](instances) | Compiling a component once and running a fresh instance of it per request, concurrently, with per-request host state. |

`go test ./examples/...` runs every example and checks its output.

## The component

The component examples run one component, [plugin](plugin), written in
Rust. Its WIT, [plugin/wit/plugin.wit](plugin/wit/plugin.wit):

```wit
interface host {         // imported: implemented in Go
  enum level { debug, info, warn }
  log: func(level: level, msg: string);
  setting: func(key: string) -> option<string>;
}

interface greeter {      // exported: implemented by the plugin
  record stats { words: u32, letters: u32 }
  greet: func(name: string) -> string;
  analyze: func(text: string) -> result<stats, string>;
  greeted: func() -> u32;
}
```

The built component, `plugin.wasm`, and the generated bindings, under
`plugin/bindings`, are checked in:

- **The component:** `plugin/guest/build.sh` rebuilds it. It needs Rust
  with the `wasm32-unknown-unknown` target, and
  [wasm-tools](https://github.com/bytecodealliance/wasm-tools).
- **The bindings:** `go generate ./examples/plugin` regenerates them with
  `cmd/witgen`, which also needs wasm-tools.
- **The core example's module:** `go generate ./examples/core` rebuilds
  `shout.wasm` from `shout.wat`.
