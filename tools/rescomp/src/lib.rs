#![no_std]
extern crate alloc;

use alloc::string::String;
use alloc::vec::Vec;
use core::cell::{Cell, RefCell};

wit_bindgen::generate!({ world: "res", path: "wit" });

use exports::watigo::res::api::{Acc, AccBorrow, Guest, GuestAcc};
use watigo::res::host::{self, Counter};

/// The guest is single-threaded: statics need no locking.
struct G<T>(T);
unsafe impl<T> Sync for G<T> {}

static KEPT: G<RefCell<Option<Counter>>> = G(RefCell::new(None));
static LIVE: G<Cell<u32>> = G(Cell::new(0));

struct Component;

impl Guest for Component {
    type Acc = MyAcc;

    fn bump(c: &Counter, n: u32) -> u32 {
        c.add(n);
        c.add(n);
        c.get()
    }
    fn keep(c: Counter) {
        KEPT.0.replace(Some(c));
    }
    fn drop_kept() {
        KEPT.0.replace(None);
    }
    fn pass(c: Counter) -> Counter {
        c
    }
    fn make(start: u32) -> Counter {
        let c = Counter::new(start);
        c.add(1);
        c
    }
    fn make2(start: u32) -> Counter {
        host::make_counter(start)
    }
    fn total_of(a: AccBorrow<'_>) -> u64 {
        a.get::<MyAcc>().total()
    }
    fn consume(a: Acc) -> u64 {
        a.get::<MyAcc>().total()
    }
    fn try_parse(s: String) -> Result<u32, String> {
        host::parse(&s).map(|n| n + 1)
    }
    fn try_check(ok: bool) -> Result<(), ()> {
        host::check(ok)
    }
    fn live() -> u32 {
        LIVE.0.get()
    }
    fn make_accs(n: u32) -> Vec<Acc> {
        (0..n).map(|i| Acc::new(MyAcc::new(i as u64))).collect()
    }
    fn sum_accs(xs: Vec<AccBorrow<'_>>) -> u64 {
        xs.iter().map(|a| a.get::<MyAcc>().total()).sum()
    }
    fn sum_counters(xs: Vec<Counter>) -> u32 {
        xs.iter().map(|c| c.get()).sum()
    }
    fn make_counters(n: u32) -> Vec<Counter> {
        (0..n).map(Counter::new).collect()
    }
}

struct MyAcc(Cell<u64>);

impl GuestAcc for MyAcc {
    fn new(start: u64) -> Self {
        LIVE.0.set(LIVE.0.get() + 1);
        MyAcc(Cell::new(start))
    }
    fn push(&self, x: u64) {
        self.0.set(self.0.get() + x);
    }
    fn total(&self) -> u64 {
        self.0.get()
    }
}

impl Drop for MyAcc {
    fn drop(&mut self) {
        LIVE.0.set(LIVE.0.get() - 1);
    }
}

export!(Component);

#[global_allocator]
static A: dlmalloc::GlobalDlmalloc = dlmalloc::GlobalDlmalloc;

#[panic_handler]
fn panic(_: &core::panic::PanicInfo) -> ! {
    core::arch::wasm32::unreachable()
}
