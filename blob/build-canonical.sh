#!/bin/sh
# Builds the four checked-in blobs, internal/rt/blob_*.so.gz, and their
# third-party notices, THIRD_PARTY_LICENSES (third-party.sh), in the canonical
# build environment: a pinned linux/arm64 container. Any machine with Docker
# builds the same bytes from the same sources (docs/development.md,
# "Reproducible builds"); on an x86 machine Docker emulates arm64, slowly.
#
#   blob/build-canonical.sh
#
# build.sh and build-x86_64.sh, run natively, build working blobs for
# development, but on another host triple they differ from these.
#
# Cargo's output and registry cache are kept in Docker volumes named
# $BLOB_BUILD_CACHE-* (default watigo-blob), apart from blob/target*.
set -e
cd "$(dirname "$0")"
ROOT=$(cd .. && pwd)
CACHE=${BLOB_BUILD_CACHE:-watigo-blob}

# rust:1.97.1-slim-trixie: Debian with rustup and Rust 1.97.1, and the C
# toolchain that build scripts link with. Its Rust must be
# rust-toolchain.toml's.
BASE=rust@sha256:8e8cf8f7fd54a2d23d5a743b3a03f56e26b6c774276c33fa0595111704ebb15c
DOCKERFILE="FROM $BASE
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl patch && rm -rf /var/lib/apt/lists/*
RUN rustup component add rust-src llvm-tools
"
if command -v sha256sum >/dev/null; then SHA256=sha256sum; else SHA256="shasum -a 256"; fi
IMAGE=watigo-blob-build:$(printf '%s' "$DOCKERFILE" | $SHA256 | cut -c1-16)
docker image inspect "$IMAGE" >/dev/null 2>&1 ||
  printf '%s' "$DOCKERFILE" | docker build --platform linux/arm64 -q -t "$IMAGE" - >/dev/null

# vendor/ is shared with native builds. It's recreated only when vendor.sh
# or a patch changes (the stamp is a hidden file, which the build id skips),
# so that the cached build output stays valid.
docker run --rm --platform linux/arm64 \
  -v "$ROOT":/src -w /src/blob \
  -v "$CACHE-target":/src/blob/target \
  -v "$CACHE-target-x86":/src/blob/target-x86 \
  -v "$CACHE-registry":/usr/local/cargo/registry \
  -e HOST_UID="$(id -u)" -e HOST_GID="$(id -g)" \
  "$IMAGE" sh -c '
set -e
stamp=$(cat vendor.sh patches/* | sha256sum | cut -c1-64)
if [ "$(cat vendor/.stamp 2>/dev/null)" != "$stamp" ]; then
  ./vendor.sh
  echo "$stamp" >vendor/.stamp
fi
./build.sh
./build.sh compiler
./build-x86_64.sh
./build-x86_64.sh compiler
./third-party.sh
chown -R "$HOST_UID:$HOST_GID" vendor ../THIRD_PARTY_LICENSES ../internal/rt/blob_arm64.so.gz ../internal/rt/blob_arm64_compiler.so.gz \
  ../internal/rt/blob_amd64.so.gz ../internal/rt/blob_amd64_compiler.so.gz
'
