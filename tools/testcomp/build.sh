#!/bin/sh
# Builds the test component used by the tests.
set -e
cd "$(dirname "$0")"
TC=$HOME/.rustup/toolchains/stable-aarch64-apple-darwin
PATH=$TC/bin:$PATH cargo build --release --target wasm32-unknown-unknown
OUT=../../internal/testdata
mkdir -p $OUT
wasm-tools component new target/wasm32-unknown-unknown/release/testcomp.wasm -o $OUT/guest.wasm
wasm-tools validate $OUT/guest.wasm
ls -l $OUT/guest.wasm
