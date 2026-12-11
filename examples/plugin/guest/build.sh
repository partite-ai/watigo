#!/bin/sh
# Builds the plugin component, ../plugin.wasm. Needs Rust's
# wasm32-unknown-unknown target and wasm-tools.
set -e
cd "$(dirname "$0")"
# rustup's stable toolchain, which has the target, ahead of any other Rust on
# PATH.
if command -v rustup >/dev/null; then
  PATH=$(rustup run stable rustc --print sysroot)/bin:$PATH
fi
cargo build --release --target wasm32-unknown-unknown
wasm-tools component new target/wasm32-unknown-unknown/release/plugin.wasm -o ../plugin.wasm
wasm-tools validate ../plugin.wasm
ls -l ../plugin.wasm
