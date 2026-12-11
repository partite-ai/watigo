#!/bin/sh
# Builds the wasmtime runtime blob: a position-independent ELF shared object
# with no imports and no libc, loaded by internal/rt without cgo.
#
#   blob/build.sh            runtime only    -> blob_arm64.so.gz
#   blob/build.sh compiler   with Cranelift  -> blob_arm64_compiler.so.gz
set -e
cd "$(dirname "$0")"
. ./env.sh
FEATURES=${1:+--features $1}
# Cargo's JSON messages name every package compiled for the target, fresh or
# rebuilt: their manifests go to target/crates*.txt, for third-party.sh. (Build
# scripts and proc macros run on the build host, and are built outside
# target/aarch64-unknown-none.)
mkdir -p target
RUSTC_BOOTSTRAP=1 cargo build --locked --release $FEATURES --message-format=json-render-diagnostics >target/units.json
sed -n 's|^{"reason":"compiler-artifact".*"manifest_path":"\([^"]*\)".*"filenames":\["[^"]*/aarch64-unknown-none/release/.*|\1|p' \
  target/units.json | sort -u >target/crates${1:+_$1}.txt
LLD=$TOOLS/rust-lld
OUT=../internal/rt/blob_arm64${1:+_$1}.so.gz
# Segments start on separate 64 KiB pages in memory (4/16/64 KiB-page hosts);
# Go copies them rather than mapping the file, so no file padding is needed.
$LLD -flavor gnu -shared -Bsymbolic --gc-sections -z defs -z max-page-size=65536 \
  -z noseparate-code --hash-style=gnu --version-script=exports.map \
  --whole-archive target/aarch64-unknown-none/release/libwatigo_blob.a --no-whole-archive \
  -o target/blob${1:+_$1}.unstripped.so
# Go's linux/arm64 signal handler reads the current goroutine from x28, and
# darwin may clobber x18 (.cargo/config.toml reserves both): the blob must
# never mention either, except for watigo_windows_teb, which reads the TEB
# from x18 on Windows only (src/signals.rs).
if $TOOLS/llvm-objdump -d --no-show-raw-insn target/blob${1:+_$1}.unstripped.so |
  awk '/^[0-9a-f]+ <.*>:$/ { fn = $2 } fn != "<watigo_windows_teb>:" && /(^|[^0-9A-Za-z_])[xw](18|28)([^0-9A-Za-z_]|$)/' | grep .; then
  echo "blob uses x18 or x28" >&2
  exit 1
fi
$TOOLS/rust-objcopy --strip-all target/blob${1:+_$1}.unstripped.so target/blob${1:+_$1}.so
# Embedded compressed, to 40%: internal/rt inflates it when it loads it. -n
# keeps the name and time out of the file.
gzip -9 -n -c target/blob${1:+_$1}.so >$OUT
ls -l $OUT target/blob${1:+_$1}.so target/blob${1:+_$1}.unstripped.so | awk '{print $5, $9}'
