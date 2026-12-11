#!/bin/sh
# Builds the wasi:http test component into internal/testdata/httpproxy.wasm.
set -e
cd "$(dirname "$0")"
TC=$HOME/.rustup/toolchains/stable-aarch64-apple-darwin
PATH=$TC/bin:$PATH cargo build --offline --release --target wasm32-wasip2
OUT=../../internal/testdata
cp target/wasm32-wasip2/release/httpcomp.wasm $OUT/httpproxy.wasm
wasm-tools validate $OUT/httpproxy.wasm
ls -l $OUT/httpproxy.wasm
