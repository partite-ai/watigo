#!/bin/sh
# Builds the wasmtime runtime blob for x86_64 (see build.sh for arm64):
#
#   blob/build-x86_64.sh            runtime only    -> blob_amd64.so.gz
#   blob/build-x86_64.sh compiler   with Cranelift  -> blob_amd64_compiler.so.gz
#
# The built-in x86_64-unknown-none target is soft-float, but Cranelift's code
# and wasmtime's libcalls pass floats in SSE registers. So this builds for a
# copy of it with the normal hard-float System V ABI,
# targets/x86_64-unknown-none.json. It keeps the built-in name so that wasmtime
# sees the triple it compiles for as the host triple. wasmtime is told about
# the float ABI with Config::x86_float_abi_ok (blob/src/lib.rs). Custom target
# specs need -Zbuild-std, which the blob uses anyway.
set -e
cd "$(dirname "$0")"
. ./env.sh
export CARGO_TARGET_DIR=${CARGO_TARGET_DIR:-target-x86}
# No unwind tables: see .cargo/config.toml.
export CARGO_TARGET_X86_64_UNKNOWN_NONE_RUSTFLAGS="-C relocation-model=pic -C force-unwind-tables=no"
FEATURES=${1:+--features $1}
# The packages compiled for the target, for third-party.sh: see build.sh.
mkdir -p $CARGO_TARGET_DIR
RUSTC_BOOTSTRAP=1 cargo build --locked -Zjson-target-spec --release --target "$PWD/targets/x86_64-unknown-none.json" $FEATURES \
  --message-format=json-render-diagnostics >$CARGO_TARGET_DIR/units.json
sed -n 's|^{"reason":"compiler-artifact".*"manifest_path":"\([^"]*\)".*"filenames":\["[^"]*/x86_64-unknown-none/release/.*|\1|p' \
  $CARGO_TARGET_DIR/units.json | sort -u >$CARGO_TARGET_DIR/crates${1:+_$1}.txt
LLD=$TOOLS/rust-lld
OUT=../internal/rt/blob_amd64${1:+_$1}.so.gz
$LLD -flavor gnu -m elf_x86_64 -shared -Bsymbolic --gc-sections -z defs -z max-page-size=65536 \
  -z noseparate-code --hash-style=gnu --version-script=exports.map \
  --whole-archive $CARGO_TARGET_DIR/x86_64-unknown-none/release/libwatigo_blob.a --no-whole-archive \
  -o $CARGO_TARGET_DIR/blob${1:+_$1}.unstripped.so
$TOOLS/rust-objcopy --strip-all $CARGO_TARGET_DIR/blob${1:+_$1}.unstripped.so $CARGO_TARGET_DIR/blob${1:+_$1}.so
# Embedded compressed, to 40%: internal/rt inflates it when it loads it. -n
# keeps the name and time out of the file.
gzip -9 -n -c $CARGO_TARGET_DIR/blob${1:+_$1}.so >$OUT
ls -l $OUT $CARGO_TARGET_DIR/blob${1:+_$1}.so $CARGO_TARGET_DIR/blob${1:+_$1}.unstripped.so | awk '{print $5, $9}'
