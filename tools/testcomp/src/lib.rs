#![no_std]
extern crate alloc;

use alloc::format;
use alloc::string::String;
use alloc::vec::Vec;

wit_bindgen::generate!({ world: "guest", path: "wit" });

use exports::watigo::test::api::{Color, Guest, Perms, Shape};
use watigo::test::host::{self, Everything, Mixed, Point};

struct Component;

impl Guest for Component {
    fn add(a: u32, b: u32) -> u32 {
        a.wrapping_add(b)
    }
    fn greet(name: String) -> String {
        format!("hello, {name}!")
    }
    fn sum(xs: Vec<u32>) -> u64 {
        xs.iter().map(|&x| x as u64).sum()
    }
    fn echo_bytes(b: Vec<u8>) -> Vec<u8> {
        b
    }
    fn call_add_one(n: u32) -> u32 {
        let mut x = 0;
        for _ in 0..n {
            x = host::add_one(x);
        }
        x
    }
    fn call_log(msg: String, n: u32) {
        for _ in 0..n {
            host::log(&msg);
        }
    }
    fn transform(p: Point, k: i32) -> Point {
        host::scale(p, k)
    }
    fn echo(v: Everything) -> Everything {
        host::echo(&v)
    }
    fn echo_mixed(m: Mixed, n: Option<f32>) -> (Mixed, Option<f32>) {
        host::echo_mixed(&m, n)
    }
    fn echo_scalars(a: bool, b: i8, c: u16, d: i64, e: f32, f: f64, g: char) -> (bool, i8, u16, i64, f32, f64, char) {
        host::echo_scalars(a, b, c, d, e, f, g)
    }
    fn alias_in(n: u32, size: u32) -> u64 {
        // Built by hand: the bindings can't express aliasing.
        let data = alloc::vec![b'a'; size as usize];
        let pairs: Vec<[u32; 2]> = (0..n).map(|_| [data.as_ptr() as u32, size]).collect();
        unsafe { raw_take_strings(pairs.as_ptr(), n as usize) as u64 }
    }
    fn alias_out(n: u32, size: u32) -> Vec<String> {
        let mut s = String::from_utf8(alloc::vec![b'a'; size as usize]).unwrap();
        let (p, len, cap) = (s.as_mut_ptr(), s.len(), s.capacity());
        core::mem::forget(s);
        (0..n).map(|_| unsafe { String::from_raw_parts(p, len, cap) }).collect()
    }
    fn describe(c: Color, s: Shape, p: Perms, o: Option<String>) -> Result<String, u32> {
        if p == Perms::empty() {
            return Err(7);
        }
        Ok(format!("{c:?} {s:?} {p:?} {o:?}"))
    }
}

export!(Component);

#[link(wasm_import_module = "watigo:test/host")]
unsafe extern "C" {
    #[link_name = "take-strings"]
    fn raw_take_strings(pairs: *const [u32; 2], n: usize) -> i64;
}

#[global_allocator]
static A: dlmalloc::GlobalDlmalloc = dlmalloc::GlobalDlmalloc;

#[panic_handler]
fn panic(_: &core::panic::PanicInfo) -> ! {
    core::arch::wasm32::unreachable()
}
