//! The wasmtime runtime as a self-contained native code image for Go.
//!
//! Built for a bare-metal target (no OS, no libc) and loaded by the Go runtime
//! without cgo. Everything here is plain wasmtime API usage; the only things
//! the image needs from outside are in [`HostTable`], provided by Go, and
//! Go's services, called through [`go`].
//!
//! Every exported function is `extern "C"` and called by Go through its
//! native-code switching (internal/rt), on a native stack Go provides.

#![no_std]

extern crate alloc;

mod platform;
mod go;
#[cfg(target_arch = "aarch64")]
mod mem_aarch64;
#[cfg(feature = "component-model")]
mod component;
mod externs;
#[cfg(feature = "compiler")]
mod parallel;
mod refs;
mod signals;

use alloc::boxed::Box;
use alloc::format;

use alloc::sync::Arc;
use core::mem::MaybeUninit;
use core::ptr;
use core::sync::atomic::{AtomicU32, Ordering};
use wasmtime::{
    AsContextMut, Caller, Config, CustomCodeMemory, Engine, Error, Func, FuncType, Instance, Memory, Module,
    Result, Store, StoreContextMut, Trap, UpdateDeadline, ValRaw, ValType, ensure,
};

/// Facts provided by Go. Keep in sync with Go's `hostTable`. Go's services
/// are the exits, in [`go`].
#[repr(C)]
pub struct HostTable {
    pub page_size: usize,
    /// CPU features of the host: bit 0 lse, 1 paca, 2 fp16, 3 dotprod, 4 i8mm
    /// (aarch64); on x86_64 the bits follow `X86_FEATURES`.
    pub cpu_features: u64,
    /// Go's exit entry (internal/rt asm `exitToGo`), where the exits jump.
    pub go_exit: usize,
}

pub(crate) static mut HOST: MaybeUninit<HostTable> = MaybeUninit::uninit();

#[inline(always)]
pub(crate) fn host() -> &'static HostTable {
    unsafe { (*ptr::addr_of!(HOST)).assume_init_ref() }
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_init(table: *const HostTable) {
    unsafe { ptr::write(ptr::addr_of_mut!(HOST), MaybeUninit::new(ptr::read(table))) }
}

/// An error returned to Go. `trap` is the trap code, or -1 if not a trap.
#[repr(C)]
pub struct GtError {
    msg: *mut u8,
    len: usize,
    trap: i32,
}

fn to_error(e: Error) -> *mut GtError {
    let trap = match e.downcast_ref::<Trap>() {
        Some(t) => trap_code(*t),
        None => -1,
    };
    let msg = format!("{e:?}").into_boxed_str();
    let len = msg.len();
    Box::into_raw(Box::new(GtError {
        msg: Box::into_raw(msg) as *mut u8,
        len,
        trap,
    }))
}

fn trap_code(t: Trap) -> i32 {
    match t {
        Trap::StackOverflow => 0,
        Trap::MemoryOutOfBounds => 1,
        Trap::HeapMisaligned => 2,
        Trap::TableOutOfBounds => 3,
        Trap::IndirectCallToNull => 4,
        Trap::BadSignature => 5,
        Trap::IntegerOverflow => 6,
        Trap::IntegerDivisionByZero => 7,
        Trap::BadConversionToInteger => 8,
        Trap::UnreachableCodeReached => 9,
        Trap::Interrupt => 10,
        Trap::OutOfFuel => 11,
        _ => 100,
    }
}

pub(crate) fn err_or_null(r: Result<()>) -> *mut GtError {
    r.err().map_or(ptr::null_mut(), to_error)
}

pub(crate) fn ret<T>(r: Result<T>, err: *mut *mut GtError) -> Option<T> {
    match r {
        Ok(v) => Some(v),
        Err(e) => {
            unsafe { *err = to_error(e) };
            None
        }
    }
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_error_free(e: *mut GtError) {
    unsafe {
        let e = Box::from_raw(e);
        drop(Box::from_raw(ptr::slice_from_raw_parts_mut(e.msg, e.len)));
    }
}

pub(crate) unsafe fn str_arg<'a>(p: *const u8, len: usize) -> Result<&'a str> {
    let b = unsafe { core::slice::from_raw_parts(p, len) };
    core::str::from_utf8(b).map_err(|_| Error::msg("invalid utf-8"))
}

// Engine.

struct CodeMemory;

impl CustomCodeMemory for CodeMemory {
    fn required_alignment(&self) -> usize {
        host().page_size
    }

    fn publish_executable(&self, ptr: *const u8, len: usize) -> Result<()> {
        ensure!(unsafe { crate::go::publish(ptr, len) } == 0, "publish failed");
        ensure!(signals::add_code(ptr as usize, len), "too many code images");
        Ok(())
    }

    fn unpublish_executable(&self, ptr: *const u8, len: usize) -> Result<()> {
        signals::remove_code(ptr as usize);
        ensure!(unsafe { crate::go::unpublish(ptr, len) } == 0, "unpublish failed");
        Ok(())
    }
}

fn detect_host_feature(feature: &str) -> Option<bool> {
    let bit = match feature {
        #[cfg(target_arch = "aarch64")]
        "lse" => 0,
        #[cfg(target_arch = "aarch64")]
        "paca" => 1,
        #[cfg(target_arch = "aarch64")]
        "fp16" => 2,
        #[cfg(target_arch = "aarch64")]
        "dotprod" => 3,
        #[cfg(target_arch = "aarch64")]
        "i8mm" => 4,
        // x86_64: the order of X86_FEATURES (Go: cpu_amd64.go).
        #[cfg(target_arch = "x86_64")]
        f => X86_FEATURES.iter().position(|&n| n == f)?,
        #[cfg(not(target_arch = "x86_64"))]
        _ => return None,
    };
    Some(host().cpu_features & (1 << bit) != 0)
}

/// The x86_64 features wasmtime asks about, as bits of
/// `HostTable::cpu_features`. Keep in sync with Go's cpu_amd64.go.
#[cfg(target_arch = "x86_64")]
const X86_FEATURES: [&str; 19] = [
    "sse3", "ssse3", "sse4.1", "sse4.2", "popcnt", "avx", "avx2", "fma", "bmi1", "bmi2",
    "lzcnt", "cmpxchg16b", "avxvnni", "avx512bitalg", "avx512dq", "avx512f", "avx512vl",
    "avx512vbmi", "avx512vnni",
];

/// The Cranelift flag that lets compiled code use each host feature, by the
/// name `detect_host_feature` knows it by: the pairs wasmtime checks an
/// artifact's flags against when it loads (`check_compatible_with_isa_flag`).
#[cfg(all(feature = "compiler", target_arch = "aarch64"))]
const FEATURE_FLAGS: [(&str, &str); 5] = [
    ("lse", "has_lse"),
    ("paca", "has_pauth"),
    ("fp16", "has_fp16"),
    ("dotprod", "has_dotprod"),
    ("i8mm", "has_i8mm"),
];
#[cfg(all(feature = "compiler", target_arch = "x86_64"))]
const FEATURE_FLAGS: [(&str, &str); 19] = [
    ("sse3", "has_sse3"),
    ("ssse3", "has_ssse3"),
    ("sse4.1", "has_sse41"),
    ("sse4.2", "has_sse42"),
    ("popcnt", "has_popcnt"),
    ("avx", "has_avx"),
    ("avx2", "has_avx2"),
    ("fma", "has_fma"),
    ("bmi1", "has_bmi1"),
    ("bmi2", "has_bmi2"),
    ("lzcnt", "has_lzcnt"),
    ("cmpxchg16b", "has_cmpxchg16b"),
    ("avxvnni", "has_avx_vnni"),
    ("avx512bitalg", "has_avx512bitalg"),
    ("avx512dq", "has_avx512dq"),
    ("avx512f", "has_avx512f"),
    ("avx512vl", "has_avx512vl"),
    ("avx512vbmi", "has_avx512vbmi"),
    ("avx512vnni", "has_avx512vnni"),
];

/// `target` is the target triple the engine compiles for:
/// `aarch64-unknown-none` or `x86_64-unknown-none` (watigo's Target).
/// `host_features` lets the code the engine compiles use every optional CPU
/// feature this host has; without it, the code uses only the architecture's
/// baseline, and loads on any host of it.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_engine_new(
    target: *const u8,
    target_len: usize,
    signal_traps: bool,
    winch: bool,
    host_features: bool,
    err: *mut *mut GtError,
) -> *mut Engine {
    let r = (|| {
        let mut c = Config::new();
        // An explicit target, which the blob needs (wasmtime's idea of the
        // host is the blob's own bare-metal target), turns off wasmtime's
        // inference of the host's CPU features, so they're enabled here.
        c.target(unsafe { str_arg(target, target_len)? })?;
        #[cfg(feature = "compiler")]
        if host_features {
            for (feature, flag) in FEATURE_FLAGS {
                if detect_host_feature(feature) == Some(true) {
                    unsafe { c.cranelift_flag_enable(flag) };
                }
            }
        }
        #[cfg(not(feature = "compiler"))]
        let _ = host_features;
        // Artifacts are tagged with the build id, not wasmtime's version:
        // our patches change what's compiled, and wasmtime's version doesn't.
        c.module_version(wasmtime::ModuleVersionStrategy::Custom(BUILD_ID.into()))?;
        // Each linear memory reserves 4GiB of address space, all a 32-bit
        // memory can address, and grows by making more of it accessible: it
        // never moves, and growing never copies. GC heaps copy these.
        //
        // With signal_traps, where Go has installed the blob's signal
        // handler (signals.rs), wasm code traps by faulting: a 32MiB guard
        // region (wasmtime's default) after the reservation catches what
        // the reservation doesn't, so 32-bit memories need no bounds checks.
        // Otherwise every access is checked, with no guard pages.
        c.signals_based_traps(signal_traps);
        c.memory_reservation(MEMORY_RESERVATION as u64);
        c.memory_guard_size(if signal_traps { 32 << 20 } else { 0 });
        c.memory_reservation_for_growth(0);
        c.memory_may_move(false);
        // Merge each memory's data segments into one image at compile time,
        // so that instantiation copies it in with one call. This doesn't map
        // anything copy-on-write: the platform has no memory images
        // (platform.rs), so memories are still initialized by copying. With
        // it off, the module's startup function would initialize every data
        // segment separately, one call apiece: Go writes 100,000 segments,
        // which makes a function Cranelift takes 20 s or more to compile.
        c.memory_init_cow(true);
        c.epoch_interruption(true);
        // Wasm GC, and exceptions, which wasmtime builds on its GC heap.
        // DRC: the copying collector, which Collector::Auto would pick, is
        // documented as not yet functional. DRC can't collect cycles: they
        // live until the store is closed.
        c.wasm_gc(true);
        c.wasm_exceptions(true);
        c.collector(wasmtime::Collector::DeferredReferenceCounting);
        c.wasm_stack_switching(false);
        // No threads proposal: wasmtime is built without its `threads`
        // feature, which leaves wasm atomics unsupported. Keep it that way
        // unless Cranelift's aarch64 atomic loops stop naming x28. They're
        // emitted without LSE: on a host without it, and for a baseline
        // engine on any host (see blob/patches/cranelift-reserve-x28.patch).
        // Winch, the baseline compiler: it compiles several times faster
        // than Cranelift, to code that runs slower. It has no Wasm GC, but
        // compiles exceptions, on the GC heap wasmtime still provides.
        if winch {
            #[cfg(feature = "compiler")]
            {
                c.strategy(wasmtime::Strategy::Winch);
                c.wasm_gc(false);
                c.gc_support(true);
            }
            #[cfg(not(feature = "compiler"))]
            return Err(Error::msg("this build of watigo has no compiler"));
        }
        c.with_custom_code_memory(Some(Arc::new(CodeMemory)));
        unsafe { c.detect_host_feature(detect_host_feature) };
        // The x86_64 blob uses the hard-float System V ABI, like Cranelift
        // (blob/targets/x86_64-unknown-none.json), not the stock
        // x86_64-unknown-none's soft-float.
        #[cfg(target_arch = "x86_64")]
        unsafe {
            c.x86_float_abi_ok(true);
        }
        Engine::new(&c)
    })();
    ret(r, err).map_or(ptr::null_mut(), |e| Box::into_raw(Box::new(e)))
}

/// The blob's build id (build_id.rs): what its artifacts are tagged with.
const BUILD_ID: &str = env!("WATIGO_BUILD_ID");

/// Returns the build id, a static string of `*len` bytes.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_build_id(len: *mut usize) -> *const u8 {
    unsafe { *len = BUILD_ID.len() };
    BUILD_ID.as_ptr()
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_engine_free(e: *mut Engine) {
    drop(unsafe { Box::from_raw(e) })
}

/// Another handle to engine `e`, freed with `wg_engine_free`.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_engine_clone(e: *const Engine) -> *mut Engine {
    Box::into_raw(Box::new(unsafe { (*e).clone() }))
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_engine_increment_epoch(e: *const Engine) {
    unsafe { (*e).increment_epoch() }
}

// Modules.

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_module_deserialize(
    e: *const Engine,
    bytes: *const u8,
    len: usize,
    err: *mut *mut GtError,
) -> *mut Module {
    let r = unsafe { Module::deserialize(&*e, core::slice::from_raw_parts(bytes, len)) };
    ret(r, err).map_or(ptr::null_mut(), |m| Box::into_raw(Box::new(m)))
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_module_free(m: *mut Module) {
    drop(unsafe { Box::from_raw(m) })
}

// Stores.

pub struct HostData {
    id: u64,
    pub(crate) res: component::ResState,
    refs: refs::Refs,
    limits: Limits,
}

/// A store's limits (`wg_store_new`), and the store's
/// `ResourceLimiter`, which keeps count of its memories' and tables' size.
pub struct Limits {
    /// The most bytes the store's linear memories, GC heaps and tables may
    /// have in all.
    memory: usize,
    /// The most elements any one table may have.
    table_elements: usize,
    /// The most module instances, linear memories and tables the store may
    /// ever have. wasmtime reads them once, when the limiter is set
    /// (`Store::limiter`), so they're fixed when the store is made.
    instances: usize,
    memories: usize,
    tables: usize,
    /// The bytes the limiter has let the store's memories and tables have.
    /// They never shrink, and live until the store is freed.
    ///
    /// A growth is counted when it is allowed, and stays counted if it then
    /// fails: the count may be more than the store has, never less. A
    /// failure can't be matched to the growth it undoes, as wasmtime also
    /// reports failures it didn't ask about first (an overflowing
    /// `table.grow`), so undoing the last growth counted would undo one that
    /// succeeded. Growth that would
    /// fail anyway is refused before it is counted, so what's over-counted
    /// is only what the OS failed to allocate, and the memories of a failed
    /// instantiation.
    memory_used: usize,
}

/// A store's limits as Go passes them to `wg_store_new` (`rt.Limits`, with
/// watigo's defaults applied): `usize::MAX` is no limit.
#[repr(C)]
pub struct StoreLimits {
    memory: usize,
    table_elements: usize,
    instances: usize,
    memories: usize,
    tables: usize,
    /// The most resource handles the store's component instances may hold
    /// at once, in all their tables: wasmtime's `set_max_component_handles`.
    handles: usize,
}

/// The address space each linear memory and GC heap reserves: all a 32-bit
/// memory can address. Memories never move, so none can grow past it.
const MEMORY_RESERVATION: usize = 1 << 32;

/// The bytes a table element is counted as: a funcref's pointer, the
/// largest element Go can use (a GC reference takes 4).
const TABLE_ELEMENT_BYTES: usize = 8;

impl Limits {
    /// Counts `delta` more bytes, if they fit.
    fn grow(&mut self, delta: usize) -> bool {
        if self.memory_used.saturating_add(delta) > self.memory {
            return false;
        }
        self.memory_used += delta;
        true
    }
}

/// Growth failures leave the count as it is (`memory_used`): the default
/// `memory_grow_failed` and `table_grow_failed`.
impl wasmtime::ResourceLimiter for Limits {
    fn memory_growing(&mut self, current: usize, desired: usize, maximum: Option<usize>) -> Result<bool> {
        // Past the memory's own maximum, or its reservation (a 64-bit
        // memory's), growth fails anyway: refusing it here keeps it out of
        // the count.
        if desired > MEMORY_RESERVATION || maximum.is_some_and(|m| desired > m) {
            return Ok(false);
        }
        Ok(self.grow(desired.saturating_sub(current)))
    }

    fn table_growing(&mut self, current: usize, desired: usize, maximum: Option<usize>) -> Result<bool> {
        if desired > self.table_elements || maximum.is_some_and(|m| desired > m) {
            return Ok(false);
        }
        Ok(self.grow(desired.saturating_sub(current).saturating_mul(TABLE_ELEMENT_BYTES)))
    }

    fn instances(&self) -> usize {
        self.instances
    }

    fn memories(&self) -> usize {
        self.memories
    }

    fn tables(&self) -> usize {
        self.tables
    }
}

pub(crate) type GtStore = Store<HostData>;
pub(crate) type GtCaller<'a> = Caller<'a, HostData>;

// A host function runs while wasmtime has lent it the store as a context.
// The calls it makes into the store (nested calls: back into wasm, or any
// other use of the store) must go through that context, not the store,
// which the calls it is nested in are using. So a host function's context
// is published on its native stack while it runs (`lend_store`), and every
// entry point reaches its store through `store_cx`. A store runs on its own
// native stack only (Go keeps one per store), so the context on a stack is
// always its store's.

/// Runs host function `f`, lending it `cx`. GC reference handles made
/// during the call are released when it returns, unless kept.
pub(crate) fn lend_store<R>(cx: &mut StoreContextMut<'_, HostData>, f: impl FnOnce() -> R) -> R {
    let mark = cx.data_mut().refs.enter();
    let slot = platform::stack_slot(platform::STORE_CX_SLOT);
    let outer = unsafe { *slot };
    unsafe { *slot = cx as *mut StoreContextMut<'_, HostData> as *mut u8 };
    let r = f();
    unsafe { *slot = outer };
    cx.data_mut().refs.exit(mark);
    r
}

/// The context lent to the host function running on this stack: only
/// inside `lend_store`.
pub(crate) unsafe fn lent_cx<'a>() -> &'a mut StoreContextMut<'a, HostData> {
    unsafe { &mut *(*platform::stack_slot(platform::STORE_CX_SLOT) as *mut StoreContextMut<'a, HostData>) }
}

/// Store `s`, through the context lent to the host function running on this
/// stack, if any.
pub(crate) unsafe fn store_cx<'a>(s: *mut GtStore) -> StoreContextMut<'a, HostData> {
    let cx = unsafe { *platform::stack_slot(platform::STORE_CX_SLOT) } as *mut StoreContextMut<'a, HostData>;
    if cx.is_null() { unsafe { &mut *s }.as_context_mut() } else { unsafe { &mut *cx }.as_context_mut() }
}

/// A new store with `limits`, and in `interrupt` its interrupt flag, which
/// lives as long as the store: when Go cancels a call, it sets the flag and
/// advances the engine's epoch. The deadline is always one epoch ahead, so every advance
/// runs the callback, which traps if the flag is set and otherwise moves the
/// deadline on: a store is interrupted only by its own flag, though the
/// epoch is the engine's.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_store_new(
    e: *const Engine,
    id: u64,
    interrupt: *mut *const AtomicU32,
    limits: *const StoreLimits,
) -> *mut GtStore {
    let l = unsafe { &*limits };
    let limits = Limits {
        memory: l.memory,
        table_elements: l.table_elements,
        instances: l.instances,
        memories: l.memories,
        tables: l.tables,
        memory_used: 0,
    };
    let mut s = Store::new(
        unsafe { &*e },
        HostData { id, res: Default::default(), refs: Default::default(), limits },
    );
    s.limiter(|d| &mut d.limits);
    s.set_max_component_handles(l.handles);
    // Boxed, so it stays put; the callback owns it, and the store the
    // callback.
    let flag = Box::new(AtomicU32::new(0));
    unsafe { *interrupt = &*flag };
    s.epoch_deadline_callback(move |_| {
        if flag.load(Ordering::Relaxed) != 0 {
            Ok(UpdateDeadline::Interrupt)
        } else {
            Ok(UpdateDeadline::Continue(1))
        }
    });
    s.set_epoch_deadline(1);
    Box::into_raw(Box::new(s))
}

/// The bytes the store's linear memories and GC heaps have.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_store_memory_used(s: *mut GtStore) -> usize {
    unsafe { store_cx(s) }.data().limits.memory_used
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_store_free(s: *mut GtStore) {
    drop(unsafe { Box::from_raw(s) })
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_instance_free(i: *mut Instance) {
    drop(unsafe { Box::from_raw(i) })
}

/// A function, for Go. With references in its type, Go passes handles for
/// them (`refs`).
pub struct GtFunc {
    pub(crate) func: Func,
    pub(crate) refs: Option<Box<refs::RefSig>>,
    /// Its i32 and f32 results, which wasm writes as 4 bytes of an 8-byte
    /// value: Go gets them zero-extended.
    narrow: Box<[u32]>,
}

impl GtFunc {
    pub(crate) fn new(func: Func, ty: &FuncType) -> GtFunc {
        GtFunc { func, refs: refs::sig(ty), narrow: narrow(ty.results()) }
    }
}

/// The indexes of the 32-bit values in `tys`.
pub(crate) fn narrow(tys: impl Iterator<Item = ValType>) -> Box<[u32]> {
    tys.enumerate().filter(|(_, t)| matches!(t, ValType::I32 | ValType::F32)).map(|(i, _)| i as u32).collect()
}

/// Zero-extends the values at `at` from 32 bits.
pub(crate) fn zero_extend(vals: &mut [ValRaw], at: &[u32]) {
    for &i in at {
        let v = &mut vals[i as usize];
        *v = ValRaw::u64(v.get_u32() as u64);
    }
}

/// Looks up exported function `name`, which Go calls with raw values.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_instance_func(
    s: *mut GtStore,
    i: *const Instance,
    name: *const u8,
    len: usize,
    err: *mut *mut GtError,
) -> *mut GtFunc {
    let mut store = unsafe { store_cx(s) };
    let r = (|| {
        let name = unsafe { str_arg(name, len)? };
        let Some(f) = (unsafe { (*i).get_func(&mut store, name) }) else {
            return Err(Error::msg(format!("no exported function {name:?}")));
        };
        let ty = f.ty(&store);
        Ok(GtFunc::new(f, &ty))
    })();
    ret(r, err).map_or(ptr::null_mut(), |f| Box::into_raw(Box::new(f)))
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_func_free(f: *mut GtFunc) {
    drop(unsafe { Box::from_raw(f) })
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_instance_memory(
    s: *mut GtStore,
    i: *const Instance,
    name: *const u8,
    len: usize,
) -> *mut Memory {
    let Ok(name) = (unsafe { str_arg(name, len) }) else {
        return ptr::null_mut();
    };
    match unsafe { (*i).get_memory(store_cx(s), name) } {
        Some(m) => Box::into_raw(Box::new(m)),
        None => ptr::null_mut(),
    }
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_memory_free(m: *mut Memory) {
    drop(unsafe { Box::from_raw(m) })
}

/// Current base and length of a memory. The base never changes: memories
/// grow in place.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_memory_data(
    s: *mut GtStore,
    m: *const Memory,
    len: *mut usize,
) -> *mut u8 {
    let store = unsafe { store_cx(s) };
    unsafe {
        *len = (*m).data_size(&store);
        (*m).data_ptr(&store)
    }
}

/// Calls `f` with params in `vals`; results are written back to `vals`.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_func_call(
    s: *mut GtStore,
    f: *const GtFunc,
    vals: *mut ValRaw,
    nvals: usize,
) -> *mut GtError {
    let f = unsafe { &*f };
    let mut cx = unsafe { store_cx(s) };
    let vals = unsafe { core::slice::from_raw_parts_mut(vals, nvals) };
    let r = match &f.refs {
        None => unsafe { f.func.call_unchecked(cx, vals) },
        Some(sig) => refs::call(&mut cx, &f.func, sig, vals),
    };
    if r.is_ok() {
        zero_extend(vals, &f.narrow);
    }
    err_or_null(r)
}

// GC reference handles (refs.rs).

/// A new externref holding Go value `id`; 0 on error.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_externref_new(s: *mut GtStore, id: u64, err: *mut *mut GtError) -> u64 {
    ret(refs::new_extern(&mut unsafe { store_cx(s) }, id), err).unwrap_or(0)
}

/// The id of the Go value externref `h` holds.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_externref_value(s: *mut GtStore, h: u64, id: *mut u64) -> *mut GtError {
    err_or_null(refs::extern_value(&mut unsafe { store_cx(s) }, h).map(|v| unsafe { *id = v }))
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_ref_release(s: *mut GtStore, h: u64) -> *mut GtError {
    err_or_null(unsafe { store_cx(s) }.data_mut().refs.release(h))
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_ref_keep(s: *mut GtStore, h: u64) -> *mut GtError {
    err_or_null(unsafe { store_cx(s) }.data_mut().refs.keep(h))
}

/// Writes up to `n` ids of Go values whose externrefs have been collected
/// to `ids`; returns how many.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_refs_dead(s: *mut GtStore, ids: *mut u64, n: usize) -> usize {
    unsafe { store_cx(s) }.data_mut().refs.take_dead(unsafe { core::slice::from_raw_parts_mut(ids, n) })
}

// Compilation (only in the `compiler` build).

/// Compiles and loads a module from wasm bytes.
#[cfg(feature = "compiler")]
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_module_compile(
    e: *const Engine,
    bytes: *const u8,
    len: usize,
    err: *mut *mut GtError,
) -> *mut Module {
    let r = Module::new(unsafe { &*e }, unsafe { core::slice::from_raw_parts(bytes, len) });
    ret(r, err).map_or(ptr::null_mut(), |m| Box::into_raw(Box::new(m)))
}

/// Compiles wasm bytes to a precompiled artifact. Free with `wg_bytes_free`.
#[cfg(feature = "compiler")]
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_precompile(
    e: *const Engine,
    bytes: *const u8,
    len: usize,
    out_len: *mut usize,
    err: *mut *mut GtError,
) -> *mut u8 {
    let r = unsafe { &*e }.precompile_module(unsafe { core::slice::from_raw_parts(bytes, len) });
    ret(r, err).map_or(ptr::null_mut(), |v| give_vec(v, out_len))
}

/// `v` for Go, which frees it with `wg_bytes_free`; its length in `len`.
pub(crate) fn give_vec(v: alloc::vec::Vec<u8>, len: *mut usize) -> *mut u8 {
    let b = v.into_boxed_slice();
    unsafe { *len = b.len() };
    Box::into_raw(b) as *mut u8
}

/// What `bytes` is an artifact of, by its ELF header: 1 a module, 2 a
/// component, 0 neither (or not an artifact at all).
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_artifact_kind(bytes: *const u8, len: usize) -> u32 {
    match Engine::detect_precompiled(unsafe { core::slice::from_raw_parts(bytes, len) }) {
        Some(wasmtime::Precompiled::Module) => 1,
        Some(wasmtime::Precompiled::Component) => 2,
        None => 0,
    }
}

#[cfg(feature = "compiler")]
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_bytes_free(p: *mut u8, len: usize) {
    drop(unsafe { Box::from_raw(ptr::slice_from_raw_parts_mut(p, len)) })
}

/// `n` zeroed words of native memory, for Go's tapes (free with
/// `wg_words_free`).
#[unsafe(no_mangle)]
pub extern "C" fn wg_words_new(n: usize) -> *mut u64 {
    Box::into_raw(alloc::vec![0u64; n].into_boxed_slice()) as *mut u64
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_words_free(p: *mut u64, n: usize) {
    drop(unsafe { Box::from_raw(ptr::slice_from_raw_parts_mut(p, n)) })
}

// Measurement probe: Go -> native -> Go with nothing in between
// (internal/rt's BenchmarkTransition).
#[unsafe(no_mangle)]
pub extern "C" fn wg_noop() -> usize {
    0
}
