#!/bin/sh
# Builds the world-level test component (internal/testdata/worldguest.wasm).
set -e
cd "$(dirname "$0")"
TC=$HOME/.rustup/toolchains/stable-aarch64-apple-darwin
PATH=$TC/bin:$PATH cargo build --release --target wasm32-unknown-unknown
OUT=../../internal/testdata
mkdir -p $OUT
wasm-tools component new target/wasm32-unknown-unknown/release/worldcomp.wasm -o $OUT/worldguest.wasm
wasm-tools validate $OUT/worldguest.wasm
ls -l $OUT/worldguest.wasm
