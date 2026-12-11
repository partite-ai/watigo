#![no_std]
extern crate alloc;

use alloc::string::String;
use alloc::vec::Vec;
use core::cell::{Cell, RefCell};

wit_bindgen::generate!({ world: "worldguest", path: "wit" });

use exports::watigo::worlds::factory;
use exports::watigo::worlds::things::{self, Thing, ThingBorrow};

struct G<T>(T);
unsafe impl<T> Sync for G<T> {}

static COUNT: G<Cell<u32>> = G(Cell::new(0));

struct Component;

impl Guest for Component {
    fn twice(p: Pair) -> Pair {
        shout(&shout(&p))
    }
    fn ask(m: Mood) -> Mood {
        feel(m)
    }
    fn measure(s: Shape) -> u32 {
        match s {
            Shape::Dot => 0,
            Shape::Line(n) => n,
        }
    }
}

impl things::Guest for Component {
    type Thing = MyThing;
}

impl factory::Guest for Component {
    fn make(name: String) -> Thing {
        Thing::new(MyThing(RefCell::new(name)))
    }
    fn make_many(names: Vec<String>) -> Vec<Thing> {
        names.into_iter().map(|n| Thing::new(MyThing(RefCell::new(n)))).collect()
    }
    fn name_of(t: ThingBorrow<'_>) -> String {
        t.get::<MyThing>().0.borrow().clone()
    }
}

impl exports::counters::Guest for Component {
    fn next() -> u32 {
        COUNT.0.set(COUNT.0.get() + 1);
        COUNT.0.get()
    }
}

struct MyThing(RefCell<String>);

impl things::GuestThing for MyThing {
    fn new(name: String) -> Self {
        MyThing(RefCell::new(name))
    }
    fn name(&self) -> String {
        self.0.borrow().clone()
    }
    fn rename(&self, name: String) {
        self.0.replace(name);
    }
}

export!(Component);

#[global_allocator]
static A: dlmalloc::GlobalDlmalloc = dlmalloc::GlobalDlmalloc;

#[panic_handler]
fn panic(_: &core::panic::PanicInfo) -> ! {
    core::arch::wasm32::unreachable()
}
