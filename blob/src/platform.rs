//! Platform layer: the symbols wasmtime's custom (no-OS) platform support
//! requires, the global allocator, and the panic handler.
//!
//! Anything that needs the OS (memory mapping, changing page protection) is
//! forwarded to Go through the host table; everything else is implemented
//! here without leaving native code.

use crate::host;
use core::alloc::{GlobalAlloc, Layout};
use core::cell::UnsafeCell;
use core::ops::{Deref, DerefMut};
use core::ptr;
use core::sync::atomic::{AtomicU32, AtomicUsize, Ordering};
use dlmalloc::Dlmalloc;

/// Every native stack the Go runtime runs this code on is a mapping of this
/// size aligned to this size. Its first word points to the owning thread's
/// header: the base of that thread's main native stack, which holds the
/// wasmtime TLS slots (+8), the blob's own slots (+40, from
/// `PARAM_FRAMES_SLOT`), then Go's call context (+128). A main stack
/// points to itself; a fiber stack points to the stack of the thread that
/// owns it, so TLS and exits to Go work the same on both. Keep in sync with Go.
pub const NATIVE_STACK_SIZE: usize = 8 << 20;

/// Where Go's call context (internal/rt `callCtx`) is in a thread's header.
pub const CALL_CTX_OFFSET: usize = 128;

/// "Thread-local" storage, per native stack rather than per OS thread: a
/// goroutine may resume on a different OS thread every time native code calls
/// out to Go, but it always stays on its own native stack.
#[inline(always)]
fn stack_slots() -> *mut *mut u8 {
    let sp: usize;
    #[cfg(target_arch = "aarch64")]
    unsafe { core::arch::asm!("mov {}, sp", out(reg) sp, options(nomem, nostack)) };
    #[cfg(target_arch = "x86_64")]
    unsafe { core::arch::asm!("mov {}, rsp", out(reg) sp, options(nomem, nostack)) };
    // sp - 1: a function that has pushed nothing yet may run with sp at the
    // top of the stack, which is the next stack's base.
    let hdr = unsafe { *(((sp - 1) & !(NATIVE_STACK_SIZE - 1)) as *const *mut *mut u8) };
    unsafe { hdr.add(1) }
}

/// The header slot after wasmtime's four: the host-call parameter frames of
/// this native stack (`component::ParamFrames`).
pub const PARAM_FRAMES_SLOT: usize = 4;

/// The header slot after that: the store context lent to the innermost host
/// function running on this native stack, if any (`crate::store_cx`).
pub const STORE_CX_SLOT: usize = 5;

/// The last header slot, before the call context: how many native stacks a
/// compile call on this one may use at once (`crate::parallel`). Go sets it
/// around compile calls; 0 or 1 compiles sequentially.
#[cfg(feature = "compiler")]
pub const COMPILE_WORKERS_SLOT: usize = 6;

/// The allocator's cache of small free chunks for this native stack
/// (`ThreadCache`), or null until its first small allocation.
const THREAD_CACHE_SLOT: usize = 7;

/// One of the blob's own per-native-stack slots.
#[inline(always)]
pub fn stack_slot(slot: usize) -> *mut *mut u8 {
    unsafe { stack_slots().add(slot) }
}

// Virtual memory (wasmtime's custom-virtual-memory platform API): forwarded
// to Go, which maps with mmap/mprotect or VirtualAlloc. Keep in sync with Go's
// vm* constants.
pub const VM_MAP: usize = 0;
pub const VM_PROTECT: usize = 1;
pub const VM_REMAP: usize = 2;
pub const VM_UNMAP: usize = 3;

#[unsafe(no_mangle)]
pub extern "C" fn wasmtime_mmap_new(size: usize, prot_flags: u32, ret: &mut *mut u8) -> i32 {
    let p = unsafe { crate::go::vm(VM_MAP, ptr::null_mut(), size, prot_flags as usize) };
    if p == 0 {
        return 1;
    }
    *ret = p as *mut u8;
    0
}

#[unsafe(no_mangle)]
pub extern "C" fn wasmtime_mmap_remap(addr: *mut u8, size: usize, prot_flags: u32) -> i32 {
    unsafe { crate::go::vm(VM_REMAP, addr, size, prot_flags as usize) as i32 }
}

#[unsafe(no_mangle)]
pub extern "C" fn wasmtime_munmap(ptr: *mut u8, size: usize) -> i32 {
    unsafe { crate::go::vm(VM_UNMAP, ptr, size, 0) as i32 }
}

#[unsafe(no_mangle)]
pub extern "C" fn wasmtime_mprotect(ptr: *mut u8, size: usize, prot_flags: u32) -> i32 {
    unsafe { crate::go::vm(VM_PROTECT, ptr, size, prot_flags as usize) as i32 }
}

#[unsafe(no_mangle)]
pub extern "C" fn wasmtime_page_size() -> usize {
    host().page_size
}

// Memory images: none. memory_init_cow is on, so wasmtime merges a memory's
// data segments into one image at compile time, and asks for a copy-on-write
// mapping of it here at instantiation: answering "no image" makes it copy the
// image in instead (the module's startup function). map_at is only called for
// an image, so never.
#[unsafe(no_mangle)]
pub extern "C" fn wasmtime_memory_image_new(
    _ptr: *const u8,
    _len: usize,
    ret: &mut *mut u8,
) -> i32 {
    *ret = ptr::null_mut();
    0
}

#[unsafe(no_mangle)]
pub extern "C" fn wasmtime_memory_image_map_at(_image: *mut u8, _addr: *mut u8, _len: usize) -> i32 {
    1
}

#[unsafe(no_mangle)]
pub extern "C" fn wasmtime_memory_image_free(_image: *mut u8) {}

#[unsafe(no_mangle)]
pub extern "C" fn wasmtime_tls_get(slot: usize) -> *mut u8 {
    debug_assert!(slot < 4);
    unsafe { *stack_slots().add(slot) }
}

#[unsafe(no_mangle)]
pub extern "C" fn wasmtime_tls_set(slot: usize, ptr: *mut u8) {
    debug_assert!(slot < 4);
    unsafe { *stack_slots().add(slot) = ptr }
}

// Locks for `custom-sync-primitives`. Spin locks: wasmtime only holds these
// briefly (registries, lazy init), never across calls into wasm or Go.
fn lock_word(lock: *mut usize) -> &'static AtomicUsize {
    unsafe { AtomicUsize::from_ptr(lock) }
}

#[unsafe(no_mangle)]
pub extern "C" fn wasmtime_sync_lock_free(_lock: *mut usize) {}

#[unsafe(no_mangle)]
pub extern "C" fn wasmtime_sync_lock_acquire(lock: *mut usize) {
    let l = lock_word(lock);
    while l
        .compare_exchange_weak(0, 1, Ordering::Acquire, Ordering::Relaxed)
        .is_err()
    {
        wait_while(|| l.load(Ordering::Relaxed) != 0);
    }
}

/// Spins while `busy`, reading only: waiting threads share the lock's cache
/// line until it's released, rather than taking it from each other with
/// failed exchanges.
#[inline(always)]
fn wait_while(busy: impl Fn() -> bool) {
    while busy() {
        core::hint::spin_loop();
    }
}

#[unsafe(no_mangle)]
pub extern "C" fn wasmtime_sync_lock_release(lock: *mut usize) {
    lock_word(lock).store(0, Ordering::Release);
}

const WRITER: usize = usize::MAX;

#[unsafe(no_mangle)]
pub extern "C" fn wasmtime_sync_rwlock_read(lock: *mut usize) {
    let l = lock_word(lock);
    loop {
        let v = l.load(Ordering::Relaxed);
        if v != WRITER
            && l.compare_exchange_weak(v, v + 1, Ordering::Acquire, Ordering::Relaxed)
                .is_ok()
        {
            return;
        }
        wait_while(|| l.load(Ordering::Relaxed) == WRITER);
    }
}

#[unsafe(no_mangle)]
pub extern "C" fn wasmtime_sync_rwlock_read_release(lock: *mut usize) {
    lock_word(lock).fetch_sub(1, Ordering::Release);
}

#[unsafe(no_mangle)]
pub extern "C" fn wasmtime_sync_rwlock_write(lock: *mut usize) {
    let l = lock_word(lock);
    while l
        .compare_exchange_weak(0, WRITER, Ordering::Acquire, Ordering::Relaxed)
        .is_err()
    {
        wait_while(|| l.load(Ordering::Relaxed) != 0);
    }
}

#[unsafe(no_mangle)]
pub extern "C" fn wasmtime_sync_rwlock_write_release(lock: *mut usize) {
    lock_word(lock).store(0, Ordering::Release);
}

#[unsafe(no_mangle)]
pub extern "C" fn wasmtime_sync_rwlock_free(_lock: *mut usize) {}

// Global allocator: dlmalloc over memory mapped by Go.

#[global_allocator]
static MALLOC: GlobalDlmalloc = GlobalDlmalloc {
    dlmalloc: Mutex::new(Dlmalloc::new_with_allocator(GoPages)),
};

/// dlmalloc behind a lock. The lock is held across an exit to Go when
/// dlmalloc needs a new segment (`GoPages`), at least 4 MiB at a time, so
/// rarely; other threads park in Go if it takes long. Most small allocations
/// don't take it (`ThreadCache`).
struct GlobalDlmalloc {
    dlmalloc: Mutex<Dlmalloc<GoPages>>,
}

/// Page-aligned allocations are rounded up to whole pages so they never share
/// a page with another allocation: the custom code memory changes page
/// protections of code images, which are allocated page-aligned.
fn alloc_size(size: usize, align: usize) -> usize {
    if align >= host().page_size {
        size.next_multiple_of(align)
    } else {
        size
    }
}

/// Allocations at least this large get a mapping of their own from Go,
/// unmapped when they're freed, as with C dlmalloc's mmap threshold (which
/// the Rust port lacks). In a dlmalloc segment, the memory of a closed
/// store's large linear memory or GC heap would stay mapped: dlmalloc never
/// releases its newest segment.
const DIRECT_MIN: usize = 1 << 20;

/// Whether an allocation of size bytes aligned to align is mapped directly.
/// The choice depends only on the layout, which every call repeats.
fn direct(size: usize, align: usize) -> bool {
    size >= DIRECT_MIN && align <= host().page_size
}

fn mapping_size(size: usize) -> usize {
    size.next_multiple_of(host().page_size)
}

// Small allocations go through a cache of free chunks per native stack, as
// in glibc's tcache: a free pushes the chunk onto its size class's list, an
// allocation pops one, and dlmalloc's lock is taken only to move a batch of
// chunks in or out. Without it, threads compiling in parallel
// (WithParallelCompilation) spend most of their time waiting for the lock:
// Cranelift allocates millions of times per second.
//
// Every chunk on class c's list has room for `class_size(c)` bytes: chunks
// come from dlmalloc at exactly that size, and are freed with a layout of
// class c, which only an allocation of class c returns. Realloc moves small
// allocations rather than resizing them, to keep it so. A chunk freed on
// another stack goes to that stack's cache. Code on a signal stack must not
// allocate: the cache is found from the stack pointer.

/// Classes of 16 bytes, the alignment of every dlmalloc chunk, up to 1 KiB.
const CLASS_BYTES: usize = 16;
const CLASSES: usize = 64;

/// Chunks class c's list holds at most: up to 8 KiB, between 4 and 32
/// chunks. A native stack's cache holds at most about 450 KiB.
fn cache_max(c: usize) -> usize {
    (8192 / class_size(c)).clamp(4, 32)
}

/// Chunks moved between class c's list and dlmalloc under one lock.
fn batch(c: usize) -> usize {
    cache_max(c) / 2
}

/// The class of allocations of `size` bytes aligned to `align`, if small.
fn small_class(size: usize, align: usize) -> Option<usize> {
    let c = size.max(1).wrapping_sub(1) / CLASS_BYTES;
    (c < CLASSES && align <= CLASS_BYTES).then_some(c)
}

fn class_size(c: usize) -> usize {
    (c + 1) * CLASS_BYTES
}

/// A list of free chunks, linked through their first word.
#[derive(Clone, Copy)]
struct FreeList {
    head: *mut u8,
    len: usize,
}

impl FreeList {
    unsafe fn push(&mut self, p: *mut u8) {
        unsafe { *(p as *mut *mut u8) = self.head };
        self.head = p;
        self.len += 1;
    }

    unsafe fn pop(&mut self) -> *mut u8 {
        let p = self.head;
        if !p.is_null() {
            self.head = unsafe { *(p as *mut *mut u8) };
            self.len -= 1;
        }
        p
    }
}

struct ThreadCache {
    lists: [FreeList; CLASSES],
}

/// Frees what the blob keeps for the native stack at `base`, a main stack
/// that a panic left unusable and that Go is about to unmap: its cache of
/// small chunks, and its host-call parameter frames. Runs on another stack.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_stack_free(base: usize) {
    // A main stack is its own header (see NATIVE_STACK_SIZE).
    let slots = unsafe { (base as *mut *mut u8).add(1) };
    let slot = unsafe { slots.add(THREAD_CACHE_SLOT) } as *mut *mut ThreadCache;
    let tc = unsafe { *slot };
    if !tc.is_null() {
        let mut m = MALLOC.dlmalloc.lock();
        for c in 0..CLASSES {
            let list = unsafe { &mut (*tc).lists[c] };
            loop {
                let p = unsafe { list.pop() };
                if p.is_null() {
                    break;
                }
                unsafe { m.free(p, class_size(c), CLASS_BYTES) };
            }
        }
        unsafe { m.free(tc as *mut u8, core::mem::size_of::<ThreadCache>(), CLASS_BYTES) };
        unsafe { *slot = ptr::null_mut() };
    }
    #[cfg(feature = "component-model")]
    unsafe {
        crate::component::free_param_frames(slots.add(PARAM_FRAMES_SLOT))
    };
}

impl GlobalDlmalloc {
    /// This native stack's cache, made at its first use; null if that fails.
    fn thread_cache(&self) -> *mut ThreadCache {
        let slot = stack_slot(THREAD_CACHE_SLOT) as *mut *mut ThreadCache;
        let mut tc = unsafe { *slot };
        if tc.is_null() {
            let size = core::mem::size_of::<ThreadCache>();
            // Zeroed: empty lists.
            tc = unsafe { self.dlmalloc.lock().calloc(size, CLASS_BYTES) } as *mut ThreadCache;
            unsafe { *slot = tc };
        }
        tc
    }

    unsafe fn alloc_small(&self, c: usize) -> *mut u8 {
        let tc = self.thread_cache();
        if tc.is_null() {
            return ptr::null_mut();
        }
        let list = unsafe { &mut (*tc).lists[c] };
        if list.head.is_null() {
            // Refill: a batch under one lock. dlmalloc may exit to Go for
            // more memory; the list is consistent throughout.
            let mut m = self.dlmalloc.lock();
            for _ in 0..batch(c) {
                let p = unsafe { m.malloc(class_size(c), CLASS_BYTES) };
                if p.is_null() {
                    break;
                }
                unsafe { list.push(p) };
            }
        }
        unsafe { list.pop() }
    }

    unsafe fn free_small(&self, p: *mut u8, c: usize) {
        let tc = self.thread_cache();
        if tc.is_null() {
            // Only if the cache couldn't be made: free directly.
            return unsafe { self.dlmalloc.lock().free(p, class_size(c), CLASS_BYTES) };
        }
        let list = unsafe { &mut (*tc).lists[c] };
        if list.len >= cache_max(c) {
            // Flush a batch under one lock.
            let mut m = self.dlmalloc.lock();
            for _ in 0..batch(c) {
                let q = unsafe { list.pop() };
                unsafe { m.free(q, class_size(c), CLASS_BYTES) };
            }
        }
        unsafe { list.push(p) };
    }
}

unsafe impl GlobalAlloc for GlobalDlmalloc {
    unsafe fn alloc(&self, layout: Layout) -> *mut u8 {
        if let Some(c) = small_class(layout.size(), layout.align()) {
            return unsafe { self.alloc_small(c) };
        }
        let size = alloc_size(layout.size(), layout.align());
        if direct(size, layout.align()) {
            return unsafe { crate::go::mmap(mapping_size(size)) };
        }
        unsafe { self.dlmalloc.lock().malloc(size, layout.align()) }
    }

    unsafe fn alloc_zeroed(&self, layout: Layout) -> *mut u8 {
        if let Some(c) = small_class(layout.size(), layout.align()) {
            let p = unsafe { self.alloc_small(c) };
            if !p.is_null() {
                unsafe { ptr::write_bytes(p, 0, layout.size()) };
            }
            return p;
        }
        let size = alloc_size(layout.size(), layout.align());
        if direct(size, layout.align()) {
            // Fresh mappings are zeroed.
            return unsafe { crate::go::mmap(mapping_size(size)) };
        }
        unsafe { self.dlmalloc.lock().calloc(size, layout.align()) }
    }

    unsafe fn realloc(&self, ptr: *mut u8, layout: Layout, new_size: usize) -> *mut u8 {
        let align = layout.align();
        let old_class = small_class(layout.size(), align);
        if old_class.is_some() && old_class == small_class(new_size, align) {
            // The chunk has room for its whole class.
            return ptr;
        }
        let old = alloc_size(layout.size(), align);
        let new = alloc_size(new_size, align);
        let small = old_class.is_some() || small_class(new_size, align).is_some();
        match (direct(old, align), direct(new, align)) {
            (false, false) if !small => unsafe { self.dlmalloc.lock().realloc(ptr, old, align, new) },
            (true, true) if mapping_size(old) == mapping_size(new) => ptr,
            _ => unsafe {
                // Into or out of a small class or a mapping of its own, or to
                // a mapping of another size: copy.
                let p = self.alloc(Layout::from_size_align_unchecked(new_size, align));
                if !p.is_null() {
                    ptr::copy_nonoverlapping(ptr, p, layout.size().min(new_size));
                    self.dealloc(ptr, layout);
                }
                p
            },
        }
    }

    unsafe fn dealloc(&self, ptr: *mut u8, layout: Layout) {
        if let Some(c) = small_class(layout.size(), layout.align()) {
            return unsafe { self.free_small(ptr, c) };
        }
        let size = alloc_size(layout.size(), layout.align());
        if direct(size, layout.align()) {
            return unsafe { crate::go::munmap(ptr, mapping_size(size)) };
        }
        unsafe { self.dlmalloc.lock().free(ptr, size, layout.align()) }
    }
}

struct GoPages;

/// Minimum size of a mapping requested from Go, to keep exits rare.
const MIN_SEGMENT: usize = 4 << 20;

unsafe impl dlmalloc::Allocator for GoPages {
    fn alloc(&self, size: usize) -> (*mut u8, usize, u32) {
        let size = size.max(MIN_SEGMENT).next_multiple_of(host().page_size);
        let p = unsafe { crate::go::mmap(size) };
        if p.is_null() {
            (core::ptr::null_mut(), 0, 0)
        } else {
            (p, size, 0)
        }
    }

    fn remap(&self, _ptr: *mut u8, _old: usize, _new: usize, _can_move: bool) -> *mut u8 {
        core::ptr::null_mut()
    }

    fn free_part(&self, _ptr: *mut u8, _old: usize, _new: usize) -> bool {
        false
    }

    fn free(&self, ptr: *mut u8, size: usize) -> bool {
        unsafe { crate::go::munmap(ptr, size) };
        true
    }

    /// Whether dlmalloc may give segments back: with false it never does, and
    /// keeps a process's peak memory, such as a closed store's large linear
    /// memory or GC heap, mapped for good. It frees whole segments only
    /// (free_part declines partial ones), and a segment may be several
    /// mappings, merged because they happened to be adjacent: Go's munmap
    /// frees every mapping in the range.
    fn can_release_part(&self, _flags: u32) -> bool {
        true
    }

    fn allocates_zeros(&self) -> bool {
        true
    }

    fn page_size(&self) -> usize {
        host().page_size
    }
}

/// A lock that spins briefly, then parks: a thread that still finds it held
/// after `SPINS` looks exits to Go and blocks there (`go::wait`), until the
/// holder releases it and wakes one waiting thread (`go::wake`). The state
/// works as in Go's runtime lock on futexes: `PARKED` is held with threads
/// possibly blocked, and only a release from `PARKED` exits to wake one.
pub(crate) struct Mutex<T> {
    data: UnsafeCell<T>,
    state: AtomicU32,
}

const UNLOCKED: u32 = 0;
const LOCKED: u32 = 1;
const PARKED: u32 = 2;

/// How many times a thread looks at a held `Mutex` before it parks. Long
/// enough that compiling on as many threads as cores rarely parks (parking
/// sooner made it slower), short enough that with more threads than cores,
/// threads waiting for one the OS has preempted give up their cores.
const SPINS: u32 = 10000;

unsafe impl<T: Send> Send for Mutex<T> {}
unsafe impl<T: Send> Sync for Mutex<T> {}

impl<T> Mutex<T> {
    pub(crate) const fn new(val: T) -> Self {
        Mutex {
            data: UnsafeCell::new(val),
            state: AtomicU32::new(UNLOCKED),
        }
    }

    pub(crate) fn lock(&self) -> MutexGuard<'_, T> {
        if self
            .state
            .compare_exchange(UNLOCKED, LOCKED, Ordering::Acquire, Ordering::Relaxed)
            .is_err()
        {
            self.lock_contended();
        }
        MutexGuard { lock: self }
    }

    #[cold]
    fn lock_contended(&self) {
        // Most holds are short: spin first, reading only.
        for _ in 0..SPINS {
            if self.state.load(Ordering::Relaxed) == UNLOCKED
                && self
                    .state
                    .compare_exchange_weak(UNLOCKED, LOCKED, Ordering::Acquire, Ordering::Relaxed)
                    .is_ok()
            {
                return;
            }
            core::hint::spin_loop();
        }
        // Then park. A thread that gets the lock here holds it as PARKED,
        // as others may still be blocked: its release wakes one.
        while self.state.swap(PARKED, Ordering::Acquire) != UNLOCKED {
            unsafe { crate::go::wait(&self.state, PARKED) };
        }
    }
}

pub(crate) struct MutexGuard<'a, T> {
    lock: &'a Mutex<T>,
}

impl<T> Deref for MutexGuard<'_, T> {
    type Target = T;
    fn deref(&self) -> &T {
        unsafe { &*self.lock.data.get() }
    }
}

impl<T> DerefMut for MutexGuard<'_, T> {
    fn deref_mut(&mut self) -> &mut T {
        unsafe { &mut *self.lock.data.get() }
    }
}

impl<T> Drop for MutexGuard<'_, T> {
    fn drop(&mut self) {
        if self.lock.state.swap(UNLOCKED, Ordering::Release) == PARKED {
            unsafe { crate::go::wake(&self.lock.state) };
        }
    }
}

// Panics abort: the message is handed to Go, which ends the process with it.

struct FixedBuf {
    buf: [u8; 1024],
    len: usize,
}

impl core::fmt::Write for FixedBuf {
    fn write_str(&mut self, s: &str) -> core::fmt::Result {
        let n = s.len().min(self.buf.len() - self.len);
        self.buf[self.len..self.len + n].copy_from_slice(&s.as_bytes()[..n]);
        self.len += n;
        Ok(())
    }
}

/// A panic ends the process (`go::abort`), as wasmtime's do when it's built
/// with `panic = "abort"`. Go's message says when it is wasmtime's "invalid
/// fault": wasm accessed memory outside any of the store's.
#[panic_handler]
fn panic(info: &core::panic::PanicInfo) -> ! {
    use core::fmt::Write;
    let mut b = FixedBuf { buf: [0; 1024], len: 0 };
    let _ = write!(b, "{info}");
    let fault = info.message().as_str() == Some("invalid fault");
    unsafe { crate::go::abort(b.buf.as_ptr(), b.len, fault as usize) }
}

