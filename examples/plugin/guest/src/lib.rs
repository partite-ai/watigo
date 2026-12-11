//! The plugin the examples run: world example:plugin/plugin, in ../wit.

#![no_std]
extern crate alloc;

use alloc::format;
use alloc::string::String;
use core::sync::atomic::{AtomicU32, Ordering};

wit_bindgen::generate!({ world: "plugin", path: "../wit" });

use example::plugin::host::{self, Level};
use exports::example::plugin::greeter::{Guest, Stats};

/// Greetings made by this instance: each instance has its own memory, so
/// its own count.
static GREETED: AtomicU32 = AtomicU32::new(0);

struct Plugin;

impl Guest for Plugin {
    fn greet(name: String) -> String {
        let n = GREETED.fetch_add(1, Ordering::Relaxed) + 1;
        let greeting = host::setting("greeting").unwrap_or_else(|| "Hello".into());
        host::log(Level::Debug, &format!("greeting #{n}: {name}"));
        format!("{greeting}, {name}!")
    }

    fn analyze(text: String) -> Result<Stats, String> {
        if text.trim().is_empty() {
            host::log(Level::Warn, "analyze: blank text");
            return Err("nothing to analyze".into());
        }
        Ok(Stats {
            words: text.split_whitespace().count() as u32,
            letters: text.chars().filter(|c| c.is_alphabetic()).count() as u32,
        })
    }

    fn greeted() -> u32 {
        GREETED.load(Ordering::Relaxed)
    }
}

export!(Plugin);

#[global_allocator]
static A: dlmalloc::GlobalDlmalloc = dlmalloc::GlobalDlmalloc;

#[panic_handler]
fn panic(_: &core::panic::PanicInfo) -> ! {
    core::arch::wasm32::unreachable()
}
