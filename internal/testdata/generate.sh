#!/bin/sh
# Regenerates the core test artifacts for one CPU architecture: basic.wasm
# (with wasm-tools) and basic[.x86_64].cwasm (with tools/refcompile, which must
# be built against blob/vendor, see its Cargo.toml). The component artifacts
# come from internal/testenv's TestWriteArtifacts.
#
#   internal/testdata/generate.sh [aarch64|x86_64]
set -e
cd "$(dirname "$0")"
ARCH=${1:-aarch64}
REFCOMPILE=${REFCOMPILE:-../../tools/refcompile/target/release/refcompile}
export TARGET=$ARCH-unknown-none
SUFFIX=
[ "$ARCH" = aarch64 ] || SUFFIX=.$ARCH
wasm-tools parse basic.wat -o basic.wasm
wasm-tools parse gc.wat -o gc.wasm
wasm-tools parse refs.wat -o refs.wasm
wasm-tools parse exceptions.wat -o exceptions.wasm
for m in linkmain linklib modimport_a modimport_b modimport; do wasm-tools parse $m.wat -o $m.wasm; done
wasm-tools parse typed.wat -o typed.wasm
for c in restables_a restables_b restables_q semver_u32 semver_string lifting ownargs; do wasm-tools parse $c.wat -o $c.wasm; done
$REFCOMPILE basic.wat basic$SUFFIX.cwasm
