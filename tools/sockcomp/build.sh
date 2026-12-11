#!/bin/sh
# Builds the wasi:sockets test command into internal/testdata/sockcmd.wasm.
set -e
cd "$(dirname "$0")"
TC=$HOME/.rustup/toolchains/stable-aarch64-apple-darwin
PATH=$TC/bin:$PATH cargo build --offline --release --target wasm32-wasip2
cp target/wasm32-wasip2/release/sockcomp.wasm ../../internal/testdata/sockcmd.wasm
