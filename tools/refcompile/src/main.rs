//! Development-only helper: compiles a core module with wasmtime 51.0.1 using
//! the configuration the blob expects, for the precompiled test artifacts
//! (internal/testdata/generate.sh).
//!
//! `refcompile <in.wat|in.wasm> <out.cwasm>`
//!
//! Environment: TARGET (default aarch64-apple-darwin), NO_SIGNAL_TRAPS
//! (explicit bounds checks).

use anyhow::{Context, Result, bail};

fn main() -> Result<()> {
    let args: Vec<String> = std::env::args().collect();
    if args.len() != 3 {
        bail!("usage: refcompile <in.wat|in.wasm> <out.cwasm>");
    }
    let input = std::fs::read(&args[1]).with_context(|| format!("reading {}", args[1]))?;
    let wasm = wat::parse_bytes(&input)?.into_owned();

    let mut config = wasmtime::Config::new();
    let target = std::env::var("TARGET").unwrap_or("aarch64-apple-darwin".into());
    config.target(&target)?;
    // Tagged with the blob's build id, as the blob tags its own artifacts.
    config.module_version(wasmtime::ModuleVersionStrategy::Custom(env!("WATIGO_BUILD_ID").into()))?;
    // Signals-based traps, as the blob's engines use; NO_SIGNAL_TRAPS=1 for
    // explicit bounds checks, as with WATIGO_SIGNAL_TRAPS=0.
    let signal_traps = std::env::var_os("NO_SIGNAL_TRAPS").is_none();
    config.signals_based_traps(signal_traps);
    // Wasm GC and exceptions, with the DRC collector (the blob's engine
    // config).
    config.wasm_gc(true);
    config.wasm_exceptions(true);
    config.collector(wasmtime::Collector::DeferredReferenceCounting);
    config.wasm_stack_switching(false);
    config.epoch_interruption(true);
    // Each memory reserves 4GiB and grows in place, never moving; with
    // signals-based traps a 32MiB guard region follows it, and otherwise
    // bounds checks are explicit (no guard pages).
    config.memory_reservation(1 << 32);
    config.memory_guard_size(if signal_traps { 32 << 20 } else { 0 });
    config.memory_reservation_for_growth(0);
    config.memory_may_move(false);
    config.memory_init_cow(false);
    config.cranelift_opt_level(wasmtime::OptLevel::Speed);
    let engine = wasmtime::Engine::new(&config)?;
    let artifact = engine.precompile_module(&wasm)?;
    std::fs::write(&args[2], &artifact)?;
    Ok(())
}
