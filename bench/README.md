# Benchmarks against other runtimes

Runs the same scenarios on the same guest components on:

- **Watigo**, through its generated bindings (`watigo/`).
- **Native**: stock wasmtime 51 from Rust (`native/`), built twice:
  - `Native`: what `cargo add wasmtime` gives, default cargo features and
    `Config::new()`. The defaults include `component-model-async`, which
    costs about 160 ns and 4 allocations on every component call.
  - `NativeWatigoConfig`: watigo's cargo features (no async component
    model, threads, ...) and engine configuration. `Watigo` minus this
    column is the cost of Go.

The scenarios, host functions and checks are in [SCENARIOS.md](SCENARIOS.md).

```sh
bench/run.sh                         # all scenarios, -count 5 -benchtime 1s
bench/run.sh -count 1 -bench 'add|echo'
```

It prints each harness's raw lines (also saved to `bench/results.txt`) and
then a Markdown table of medians (`table/`). Each harness also runs on its
own:

```sh
cd bench && go test -run '^$' -bench . ./watigo/
cargo run --release --manifest-path bench/native/Cargo.toml -- -benchtime 1s      # Native
cargo run --release --manifest-path bench/native/Cargo.toml --no-default-features \
  --target-dir bench/native/target/lean -- -benchtime 1s                          # NativeWatigoConfig
```

The native harness uses stock crates.io wasmtime, not `blob/vendor`,
and compiles the guests' `.wasm` itself: watigo's `.cwasm` artifacts are for
the patched Cranelift.
