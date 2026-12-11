# Security

watigo runs untrusted WebAssembly. A guest that gets out of its sandbox is
the bug that matters most.

## Reporting a vulnerability

Report it privately, through this repository's **Security** tab, with
**Report a vulnerability** (GitHub's private vulnerability reporting). Don't
open a public issue. Include what's needed to reproduce it: the wasm (or how
to build it), the Go program that runs it, the platform, and what happened.

Once it's fixed, the fix is released and the report published as a GitHub
security advisory, crediting you unless you'd rather not be named.

## What's a vulnerability

Something a guest, or input from outside, can do that it shouldn't:

- reading or writing memory outside the guest's own memories, tables and
  GC heap, or running code that isn't the guest's;
- crashing, hanging or corrupting the host process, other than by a trap,
  an error or an interrupted call;
- getting past a store's `Limits`, or past a WASI `Config`: its limits,
  reaching files outside its preopens, or sending HTTP requests without its
  `HTTPClient`;
- one store's guest reading or affecting another store's state;
- loading a precompiled artifact that watigo should have rejected.

Not vulnerabilities, but welcome as issues:

- what [docs/core.md](docs/core.md) and the other documents describe as
  the caller's responsibility, such as using a `Store` from two goroutines
  at once or racing a call with `Close`, and the hazards
  [docs/wasi.md](docs/wasi.md#hazards) lists;
- loading an artifact from a source you don't trust: an artifact is native
  code ([docs/compilation.md](docs/compilation.md));
- a guest using the CPU time and memory its limits and context allow.

watigo embeds wasmtime, with patches (`blob/patches`). If the bug is in
wasmtime itself, report to wasmtime under the Bytecode Alliance's 
[security policy](https://bytecodealliance.org/security).

## Supported versions

Fixes go into the latest release. Before 1.0, there are no backports to
earlier minor versions.
