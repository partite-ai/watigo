// Sets WATIGO_BUILD_ID to the blob's build id (blob/build_id.rs), which the
// artifacts are tagged with so the blob loads them.

include!("../../blob/build_id.rs");

fn main() {
    let blob = Path::new(env!("CARGO_MANIFEST_DIR")).join("../../blob");
    for input in BUILD_ID_INPUTS {
        println!("cargo:rerun-if-changed=../../blob/{input}");
    }
    println!("cargo:rustc-env=WATIGO_BUILD_ID={}", build_id(&blob));
}
