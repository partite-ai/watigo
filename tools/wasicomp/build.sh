#!/bin/sh
# Builds the WASI test command into internal/testdata/wasicmd.wasm.
set -e
cd "$(dirname "$0")"
TC=$HOME/.rustup/toolchains/stable-aarch64-apple-darwin
PATH=$TC/bin:$PATH cargo build --release --target wasm32-wasip2
cp target/wasm32-wasip2/release/wasicomp.wasm ../../internal/testdata/wasicmd.wasm
