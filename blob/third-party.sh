#!/bin/sh
# Writes THIRD_PARTY_LICENSES, the notices of the Rust crates compiled into
# the blobs, which internal/rt embeds in binary form. It reads the lists of
# crates the four builds compiled, which build.sh and build-x86_64.sh leave
# in target/ and target-x86/; build-canonical.sh runs it after them.
#
#   blob/third-party.sh
#
# Each crate's license files are included as published, each distinct text
# once. A crate published without any (some of wasmtime's, and core and
# alloc from rust-src) falls back on its license field:
#   - Apache-2.0 WITH LLVM-exception is the text of watigo's LICENSE, which
#     is wasmtime's LICENSE file;
#   - MIT OR Apache-2.0 is used under Apache-2.0, that LICENSE's first part.
set -e
cd "$(dirname "$0")"
export LC_ALL=C
OUT=../THIRD_PARTY_LICENSES
X86=${CARGO_TARGET_DIR:-target-x86}
LISTS="target/crates.txt target/crates_compiler.txt $X86/crates.txt $X86/crates_compiler.txt"
for l in $LISTS; do
  [ -f "$l" ] || { echo "third-party.sh: no $l: build the four blobs first" >&2; exit 1; }
done
if command -v sha256sum >/dev/null; then SHA256=sha256sum; else SHA256="shasum -a 256"; fi
RUST=$(sed -n 's/^channel = "\(.*\)"$/\1/p' rust-toolchain.toml)

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
mkdir "$TMP/text" "$TMP/name" "$TMP/users"
sed '/^--- LLVM Exceptions/,$d' ../LICENSE >"$TMP/Apache-2.0"

# One line per crate: name, version, license, directory.
field() { sed -n "s/^$1 = \"\(.*\)\"\$/\1/p" "$2" | head -n 1; }
cat $LISTS | sort -u | while read -r manifest; do
  name=$(field name "$manifest")
  case $name in watigo-blob*) continue ;; esac
  version=$(field version "$manifest")
  case $manifest in */lib/rustlib/src/rust/library/*) version="(Rust $RUST)" ;; esac
  printf '%s\t%s\t%s\t%s\n' "$name" "$version" "$(field license "$manifest")" "$(dirname "$manifest")"
done | sort -t "$(printf '\t')" -k1,1 -k2,2 >"$TMP/crates"

# A crate's license texts: "path label" lines.
texts() { # dir license
  found=$(ls "$1" | grep -i -E '^(licen[cs]e|copying|copyright|notice|unlicense)' || true)
  dir=$1
  if [ -z "$found" ]; then
    case $1 in */lib/rustlib/src/rust/library/*)
      dir=$(dirname "$1")
      found=$(ls "$dir" | grep -i -E '^(licen[cs]e|copying|copyright|notice)' || true) ;;
    esac
  fi
  if [ -n "$found" ]; then
    for f in $found; do echo "$dir/$f $f"; done
    return
  fi
  case $2 in
    "Apache-2.0 WITH LLVM-exception") echo "../LICENSE LICENSE (watigo's: the crate has none)" ;;
    "MIT OR Apache-2.0" | "Apache-2.0 OR MIT") echo "$TMP/Apache-2.0 Apache-2.0 (the crate has no license file)" ;;
    *) echo "third-party.sh: $1: no license file, and no text for license \"$2\"" >&2; return 1 ;;
  esac
}

TAB=$(printf '\t')
: >"$TMP/order"
: >"$TMP/rows"
while IFS=$TAB read -r name version license dir; do
  refs=
  texts "$dir" "$license" >"$TMP/files" || exit 1
  while read -r path label; do
    h=$($SHA256 "$path" | cut -c1-64)
    if [ ! -f "$TMP/text/$h" ]; then
      cp "$path" "$TMP/text/$h"
      echo "$label" >"$TMP/name/$h"
      echo "$h" >>"$TMP/order"
    fi
    printf '%s ' "$name" >>"$TMP/users/$h"
    refs="$refs [$(grep -n "^$h\$" "$TMP/order" | cut -d: -f1)]"
  done <"$TMP/files"
  case $dir in */blob/vendor/*) license="$license, modified" ;; esac
  printf '%-36s %-14s %s\n    texts:%s\n' "$name" "$version" "$license" "$refs" >>"$TMP/rows"
done <"$TMP/crates"

{
  cat <<'EOF'
Third-party software in watigo
==============================

internal/rt embeds watigo's runtime blobs (blob_*.so.gz), compiled from
blob/ and from the Rust crates below, among them the Rust standard library's
core, alloc and compiler_builtins. Those marked "modified" are compiled with
the patches in blob/patches. Each crate is listed with its version, its
license and the license texts below that it ships.

blob/third-party.sh writes this file from the crates the four blob builds
compile; blob/build-canonical.sh runs it. Don't edit it.

Outside the blobs:
- wasi/wit and tools/httpcomp/wit/deps are WASI 0.2's WIT definitions, from
  the WebAssembly WASI project (https://github.com/WebAssembly/WASI):
  copyright the contributors to the WASI specification, published by the
  WebAssembly Community Group. wasi/bindings is generated from them.
- The test components in internal/testdata and examples/plugin/plugin.wasm
  are compiled from the crates in tools/ and examples/plugin/guest, whose
  Cargo.lock files list the crates they depend on.

Crates
------

EOF
  cat "$TMP/rows"
  n=0
  while read -r h; do
    n=$((n + 1))
    printf '\n\n%s\n' "================================================================================"
    printf '[%d] %s, shipped by:\n' "$n" "$(cat "$TMP/name/$h")"
    sed 's/ $//' "$TMP/users/$h" | fold -s -w 78 | sed 's/ *$//; s/^/    /'
    printf '%s\n\n' "================================================================================"
    cat "$TMP/text/$h"
  done <"$TMP/order"
} >"$OUT"
echo "$OUT: $(wc -l <"$TMP/crates" | tr -d ' ') crates, $(wc -l <"$TMP/order" | tr -d ' ') texts"
