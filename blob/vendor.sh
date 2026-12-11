#!/bin/sh
# Recreates blob/vendor: the wasmtime and Cranelift crates the blob (and
# tools/refcompile) build against, downloaded from crates.io and patched with
# blob/patches. Run it after cloning, and after changing a patch.
#
#   blob/vendor.sh
#
# To change a patch: edit the crate in blob/vendor, then regenerate the patch
# with `diff -ruN` against a fresh copy made by this script.
set -e
cd "$(dirname "$0")"

# Applied in this order. wasmtime-51-no-pulley drops the Pulley interpreter
# backend, which wasmtime's Cranelift always includes and the blob never uses
# (it compiles to native code): 1.25 MB (arm64) to 1.4 MB (amd64) of the
# compiler blob.
# wasmtime-51-custom-parallel runs compilation's parallel loops on threads the
# embedder provides (wasmtime_parallel_run), in place of rayon, which needs std.
PATCHES="wasmtime-51-no-std-compiler cranelift-reserve-x28 winch-reserve-x28 wasmtime-51-component-raw wasmtime-51-no-pulley wasmtime-51-custom-parallel"

# sha256sum (Linux) or shasum (macOS).
if command -v sha256sum >/dev/null; then SHA256=sha256sum; else SHA256="shasum -a 256"; fi

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
mkdir "$TMP/vendor"

# directory, crate, version, sha256 of the .crate file from crates.io.
while read -r dir crate version sum; do
  f=$TMP/$crate-$version.crate
  curl -sSfL -o "$f" "https://static.crates.io/crates/$crate/$crate-$version.crate"
  if ! echo "$sum  $f" | $SHA256 -c - >/dev/null; then
    echo "vendor.sh: $crate $version: checksum mismatch" >&2
    exit 1
  fi
  mkdir "$TMP/vendor/$dir"
  tar xzf "$f" -C "$TMP/vendor/$dir" --strip-components=1
done <<EOF
wasmtime            wasmtime                    51.0.1  4fe4d7f7bae504c067d5eaf3c990f706f416d9aba0c86fbd17f69aa1625514c9
wasmtime-cranelift  wasmtime-internal-cranelift 51.0.1  158d190d15edb4baec25ea293c79b905b389c2354fccc6a59ae31974a30f024c
wasmtime-environ    wasmtime-environ            51.0.1  e121151e0fd47b956f9b6bc7959a0a48e10e4947ef133515073a7c3a952845f8
cranelift-codegen   cranelift-codegen           0.138.1 380a92c92c3532dccdc76d6aaede0d1e44bfd7e564b57ba7c594769138d4a7cd
cranelift-bforest   cranelift-bforest           0.138.1 31966de669d154078a789193b7be55db68e767f302119aa6d5f6c9eb307351ea
cranelift-entity    cranelift-entity            0.138.1 3329ddee61c0af3e8c040b68e336a85d1c48eafb05461318359823366a231a9c
cranelift-native    cranelift-native            0.138.1 3f141d6357c868a4baa8764a7965a614f044818d6a36d5aeea2b9df572bce4d9
wasmtime-winch      wasmtime-internal-winch     51.0.1  f07ec416bf520709a00c828e1dce34c9887083152046086435a0ae36598c4ae0
winch-codegen       winch-codegen               51.0.1  14050ef570635a34a6ce87ed33ef2fdbf601f46c3b99289aed8764a16027f620
EOF

for p in $PATCHES; do
  patch -d "$TMP/vendor" -p1 -s --no-backup-if-mismatch <"patches/$p.patch"
done

rm -rf vendor
mv "$TMP/vendor" vendor
echo "blob/vendor: $(ls vendor | wc -l | tr -d ' ') crates, patched with $PATCHES"
