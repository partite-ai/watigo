// Sets WATIGO_BUILD_ID, the blob's build id (see build_id.rs).

include!("build_id.rs");

fn main() {
    let dir = Path::new(env!("CARGO_MANIFEST_DIR"));
    for input in BUILD_ID_INPUTS {
        println!("cargo:rerun-if-changed={input}");
    }
    println!("cargo:rustc-env=WATIGO_BUILD_ID={}", build_id(dir));
}
