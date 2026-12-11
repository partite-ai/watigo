# Sourced by build.sh and build-x86_64.sh, in blob/: the build's environment,
# set so that a build depends only on its sources and the host's Rust host
# triple (see docs/development.md, "Reproducible builds").

# The pinned toolchain (rust-toolchain.toml) for this host, through rustup,
# which installs it if it's missing. (A rustc that isn't rustup's, such as a
# system package, lacks the rust-src -Zbuild-std needs.)
VERSION=$(sed -n 's/^channel = "\(.*\)"$/\1/p' rust-toolchain.toml)
rustup toolchain install "$VERSION" --profile minimal --component rust-src,llvm-tools >/dev/null 2>&1 ||
  { echo "blob: can't install Rust $VERSION with rustup" >&2; exit 1; }
SYSROOT=$(rustup run "$VERSION" rustc --print sysroot)
HOST=$(rustup run "$VERSION" rustc -vV | sed -n 's/^host: //p')
export PATH=$SYSROOT/bin:$PATH RUSTC=$SYSROOT/bin/rustc
# rust-lld ships with rustc; rust-objcopy and llvm-objdump need llvm-tools.
TOOLS=$SYSROOT/lib/rustlib/$HOST/bin

# cranelift-codegen's build script puts `git rev-parse HEAD` of its directory
# into its version string. vendor/ isn't a git repository, so git would find
# the enclosing one (watigo's checkout) and the blob would change with every
# commit: stop git at vendor/.
unset GIT_DIR GIT_WORK_TREE
export GIT_CEILING_DIRECTORIES=$PWD/vendor
