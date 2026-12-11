// The blob's build id: a hash of everything its code is built from — its
// sources, the vendored and patched wasmtime and Cranelift, the `std` they
// build against (std/), the locked dependency versions, and the build
// configuration. Artifacts are tagged with it (wasmtime's module version), so
// an artifact from a build of different sources isn't loaded, though
// wasmtime's own version is the same.
//
// The runtime-only and compiler blobs, of every architecture, are built from
// the same sources and share an id: an artifact the compiler build makes,
// the runtime-only build loads. Included by blob/build.rs and by
// tools/refcompile/build.rs, which tags the test artifacts the same way.

use std::path::Path;

/// The inputs hashed, relative to the blob's directory.
pub const BUILD_ID_INPUTS: &[&str] = &[
    "Cargo.toml",
    "Cargo.lock",
    ".cargo",
    "build.rs",
    "build_id.rs",
    "exports.map",
    "patches",
    "rust-toolchain.toml",
    "src",
    "std",
    "targets",
    "vendor",
];

/// The build id of the blob in dir: "watigo-" and 32 hex digits.
pub fn build_id(dir: &Path) -> String {
    let mut files = Vec::new();
    for input in BUILD_ID_INPUTS {
        collect(dir, Path::new(input), &mut files);
    }
    files.sort();
    let mut h = Fnv128::new();
    for rel in &files {
        let data = std::fs::read(dir.join(rel)).unwrap_or_else(|e| panic!("reading {}: {e}", rel.display()));
        // Slash-separated, so the id doesn't depend on the host's separator.
        let name = rel.to_str().expect("non-UTF-8 path").replace('\\', "/");
        h.write(&(name.len() as u64).to_le_bytes());
        h.write(name.as_bytes());
        h.write(&(data.len() as u64).to_le_bytes());
        h.write(&data);
    }
    format!("watigo-{:032x}", h.0)
}

fn collect(dir: &Path, rel: &Path, out: &mut Vec<std::path::PathBuf>) {
    let path = dir.join(rel);
    let Ok(meta) = std::fs::metadata(&path) else { return };
    if meta.is_dir() {
        for e in std::fs::read_dir(&path).unwrap_or_else(|e| panic!("reading {}: {e}", path.display())) {
            let e = e.expect("reading a directory entry");
            // Hidden files in an input directory (.DS_Store, editor swap
            // files) aren't sources: a stray one mustn't change the id.
            if e.file_name().as_encoded_bytes().starts_with(b".") {
                continue;
            }
            collect(dir, &rel.join(e.file_name()), out);
        }
    } else {
        out.push(rel.to_path_buf());
    }
}

/// FNV-1a, 128 bits.
struct Fnv128(u128);

impl Fnv128 {
    fn new() -> Self {
        Fnv128(0x6c62272e07bb014262b821756295c58d)
    }

    fn write(&mut self, b: &[u8]) {
        for &x in b {
            self.0 ^= x as u128;
            self.0 = self.0.wrapping_mul(0x0000000001000000000000000000013b);
        }
    }
}
