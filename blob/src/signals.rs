//! Signals-based traps: wasm code reports out-of-bounds accesses and traps
//! by faulting (SIGSEGV, SIGBUS, SIGILL, SIGFPE on x86_64), not with
//! explicit checks, and the bounds checks of 32-bit memories go away.
//!
//! Go installs `wg_signal` for those signals (internal/rt/signals_*.go) in
//! place of its own handlers, which `wg_signals_init` records. The handler
//! claims only faults in wasm code: anything else goes to Go's handler, as
//! the os/signal documentation asks of non-Go code that handles synchronous
//! signals.
//!
//! Windows has exceptions instead of signals: Go adds `wg_exception` as the
//! first vectored exception handler. It claims the same faults, and
//! Windows passes the rest on to the next handler, Go's.
//!
//! The handler does no more than that decision. For a fault in wasm code it
//! rewrites the interrupted context so that, when the signal returns, the
//! thread calls `trap_stub` on the native stack it was running on, as if
//! the faulting instruction had called it. wasmtime's trap handling then
//! runs in ordinary context: it can find its per-stack state (which the blob
//! finds from the stack pointer), allocate, and unwind to the wasm entry,
//! and the signal mask is already restored. (wasmtime does the same with
//! Mach exception ports on macOS.)
//!
//! Deciding that a pc is in wasm code mustn't take a lock a faulting thread
//! may hold, so the handler doesn't use wasmtime's code registry: the blob
//! keeps its own list of published code (`add_code`, `remove_code`), which it
//! reads without locks.

use core::ptr;
use core::sync::atomic::{AtomicPtr, AtomicUsize, Ordering};

use alloc::boxed::Box;

/// The operating systems whose signal contexts `wg_signal` reads. Keep in
/// sync with Go's `signalOS*`.
const OS_LINUX: usize = 1;
const OS_DARWIN: usize = 2;
const OS_WINDOWS: usize = 3;

/// The operating system, once Go has installed the handler; 0 before.
static OS: AtomicUsize = AtomicUsize::new(0);

/// Go's handlers, by signal number.
static PREV: [AtomicUsize; 32] = [const { AtomicUsize::new(0) }; 32];

/// Records Go's handlers (`prev`, 32 of them, by signal number, 0 where
/// there is none) before Go installs `wg_signal` in their place. On
/// Windows, where Go installs `wg_exception`, `prev` is null.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_signals_init(os: usize, prev: *const usize) {
    if !prev.is_null() {
        for (i, p) in PREV.iter().enumerate() {
            p.store(unsafe { *prev.add(i) }, Ordering::Relaxed);
        }
    }
    OS.store(os, Ordering::Release);
}

/// wasmtime's handler (`sys/custom/traphandlers.rs`): it unwinds to the
/// wasm entry if `pc` is at a trap in wasm code, and returns otherwise.
type TrapHandler = extern "C" fn(pc: usize, fp: usize, has_faulting_addr: bool, faulting_addr: usize);

static TRAP_HANDLER: AtomicUsize = AtomicUsize::new(0);

#[unsafe(no_mangle)]
pub extern "C" fn wasmtime_init_traps(handler: TrapHandler) -> i32 {
    TRAP_HANDLER.store(handler as usize, Ordering::Release);
    0
}

/// The signal handler, for the signals Go installs it for.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_signal(sig: i32, info: *mut u8, uctx: *mut u8) {
    let os = OS.load(Ordering::Acquire);
    if os != 0 && !from_user(os, info) {
        // The address that faulted, for SIGSEGV and SIGBUS: `si_addr`.
        let addr = || {
            let off = if os == OS_DARWIN { 24 } else { 16 };
            unsafe { *(info.add(off) as *const usize) }
        };
        let addr = match (os, sig) {
            (_, SIGSEGV) | (OS_LINUX, 7) | (OS_DARWIN, 10) => Some(addr()),
            _ => None,
        };
        if unsafe { redirect_to_trap(&Context::new(os, uctx), addr) } {
            return;
        }
    }
    let prev = PREV.get(sig as usize).map_or(0, |p| p.load(Ordering::Relaxed));
    if prev > 1 {
        let prev: extern "C" fn(i32, *mut u8, *mut u8) = unsafe { core::mem::transmute(prev) };
        prev(sig, info, uctx);
    }
}

const SIGSEGV: i32 = 11;

/// Whether a signal was sent by a process (`kill`, `tgkill`, `sigqueue`)
/// rather than raised by a fault: then its `si_addr` isn't an address, and
/// the thread it interrupted didn't fault. As Go's `sigFromUser`, by
/// `si_code`: the kernel's own codes are positive on Linux (`SI_USER` is 0,
/// the other senders' negative), and below `SI_USER` (0x10001) on macOS.
fn from_user(os: usize, info: *const u8) -> bool {
    let code = unsafe { *(info.add(8) as *const i32) };
    if os == OS_DARWIN { code >= 0x10001 } else { code <= 0 }
}

/// `EXCEPTION_POINTERS`.
#[repr(C)]
pub struct ExceptionPointers {
    record: *const u8,
    context: *mut u8,
}

// Exception codes (`EXCEPTION_*`) wasm code raises.
const EXCEPTION_ACCESS_VIOLATION: u32 = 0xC000_0005;
const EXCEPTION_IN_PAGE_ERROR: u32 = 0xC000_0006;
const EXCEPTION_ILLEGAL_INSTRUCTION: u32 = 0xC000_001D;
const EXCEPTION_INT_DIVIDE_BY_ZERO: u32 = 0xC000_0094;
const EXCEPTION_INT_OVERFLOW: u32 = 0xC000_0095;

// What a vectored handler returns.
const EXCEPTION_CONTINUE_EXECUTION: i32 = -1;
const EXCEPTION_CONTINUE_SEARCH: i32 = 0;

/// The vectored exception handler, on Windows: as `wg_signal`. It claims
/// only faults in wasm code, and returns the rest to Windows, which passes
/// them to the next handler.
unsafe fn exception(ptrs: *mut ExceptionPointers) -> i32 {
    if OS.load(Ordering::Acquire) != OS_WINDOWS {
        return EXCEPTION_CONTINUE_SEARCH;
    }
    let ptrs = unsafe { &*ptrs };
    // `EXCEPTION_RECORD`: `ExceptionCode` first; for access violations,
    // `ExceptionInformation[1]`, at 40, is the address.
    let addr = match unsafe { *(ptrs.record as *const u32) } {
        EXCEPTION_ACCESS_VIOLATION | EXCEPTION_IN_PAGE_ERROR => {
            Some(unsafe { *(ptrs.record.add(40) as *const usize) })
        }
        EXCEPTION_ILLEGAL_INSTRUCTION | EXCEPTION_INT_DIVIDE_BY_ZERO | EXCEPTION_INT_OVERFLOW => None,
        _ => return EXCEPTION_CONTINUE_SEARCH,
    };
    if unsafe { redirect_to_trap(&Context::new(OS_WINDOWS, ptrs.context), addr) } {
        EXCEPTION_CONTINUE_EXECUTION
    } else {
        EXCEPTION_CONTINUE_SEARCH
    }
}

/// The vectored continue handler, on Windows. Windows calls continue
/// handlers after an exception handler resumes the thread too, and Go's
/// last one ends the process for any exception that isn't Go's. This one,
/// added first, ends the search when `exception` has redirected the thread
/// to a trap: when it resumes at `trap_entry`, which nothing else jumps to.
unsafe fn exception_continue(ptrs: *mut ExceptionPointers) -> i32 {
    if OS.load(Ordering::Acquire) != OS_WINDOWS {
        return EXCEPTION_CONTINUE_SEARCH;
    }
    let cx = unsafe { Context::new(OS_WINDOWS, (*ptrs).context) };
    if cx.pc() == trap_entry() {
        EXCEPTION_CONTINUE_EXECUTION
    } else {
        EXCEPTION_CONTINUE_SEARCH
    }
}

// Windows calls the handlers with its own calling convention: on x86_64
// that isn't the blob's System V one.

#[cfg(target_arch = "x86_64")]
#[unsafe(no_mangle)]
pub unsafe extern "win64" fn wg_exception(ptrs: *mut ExceptionPointers) -> i32 {
    unsafe { exception(ptrs) }
}

#[cfg(target_arch = "x86_64")]
#[unsafe(no_mangle)]
pub unsafe extern "win64" fn wg_exception_continue(ptrs: *mut ExceptionPointers) -> i32 {
    unsafe { exception_continue(ptrs) }
}

#[cfg(target_arch = "aarch64")]
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_exception(ptrs: *mut ExceptionPointers) -> i32 {
    unsafe { exception(ptrs) }
}

#[cfg(target_arch = "aarch64")]
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_exception_continue(ptrs: *mut ExceptionPointers) -> i32 {
    unsafe { exception_continue(ptrs) }
}

/// Where `redirect_to_trap` resumes a thread: `trap_stub` itself on
/// aarch64, and on x86_64 `watigo_trap_call`, which calls it
/// (`Context::call`).
fn trap_entry() -> usize {
    #[cfg(target_arch = "aarch64")]
    return trap_stub as *const () as usize;
    #[cfg(target_arch = "x86_64")]
    return watigo_trap_call as *const () as usize;
}

/// If the thread in `cx` faulted in wasm code, makes it call `trap_stub`
/// when the handler returns, and reports true. `addr` is the address that
/// faulted, for faulting accesses.
unsafe fn redirect_to_trap(cx: &Context, addr: Option<usize>) -> bool {
    let pc = cx.pc();
    if TRAP_HANDLER.load(Ordering::Acquire) == 0 || !in_code(pc) {
        return false;
    }
    let (has_addr, addr) = addr.map_or((0, 0), |a| (1, a));
    let (stack_base, stack_limit) = if OS.load(Ordering::Relaxed) == OS_WINDOWS {
        unsafe { thread_stack_to_native(cx) }
    } else {
        (0, 0)
    };
    let args = [pc, cx.fp(), has_addr, addr, stack_base, stack_limit];
    unsafe { cx.call(trap_stub as *const () as usize, args) };
    true
}

// Windows resumes a thread from an exception only if its stack pointer is
// in the thread's stack, as the TEB gives it (`NT_TIB.StackBase` and
// `StackLimit`), and ends the process otherwise. The native stack, where
// wasm runs and `trap_stub` is to run, isn't the thread's. So the
// exception handler makes the TEB give the native stack, as Windows' own
// fibers do, and `trap_stub` gives the TEB back the thread's stack first.
// (Go resumes from its own exceptions on the thread's stack instead, at a
// stub that moves to the goroutine's: under x64 emulation that grows the
// thread's stack by a page every time.)

/// Makes the TEB give the native stack `cx` is on as the thread's stack, and
/// returns the TEB's stack base and limit, for `trap_stub` to put back.
unsafe fn thread_stack_to_native(cx: &Context) -> (usize, usize) {
    let tib = unsafe { watigo_windows_teb() } as *mut usize;
    let native = cx.sp() & !(crate::platform::NATIVE_STACK_SIZE - 1);
    unsafe {
        let saved = (*tib.add(1), *tib.add(2));
        *tib.add(1) = native + crate::platform::NATIVE_STACK_SIZE;
        *tib.add(2) = native;
        saved
    }
}

unsafe extern "C" {
    /// The current thread's TEB, which starts with `NT_TIB`: in x18 on
    /// aarch64, which build.sh lets only this function mention; at gs:0x30
    /// on x86_64.
    fn watigo_windows_teb() -> usize;
}

#[cfg(target_arch = "aarch64")]
core::arch::global_asm!(
    ".globl watigo_windows_teb",
    ".hidden watigo_windows_teb",
    ".p2align 2",
    "watigo_windows_teb:",
    "mov x0, x18",
    "ret",
);

/// Calls r10 with r11 as the return address (`Context::call`).
#[cfg(target_arch = "x86_64")]
unsafe extern "C" {
    fn watigo_trap_call();
}

#[cfg(target_arch = "x86_64")]
core::arch::global_asm!(
    ".globl watigo_trap_call",
    ".hidden watigo_trap_call",
    "watigo_trap_call:",
    "push r11",
    "jmp r10",
);

#[cfg(target_arch = "x86_64")]
core::arch::global_asm!(
    ".globl watigo_windows_teb",
    ".hidden watigo_windows_teb",
    "watigo_windows_teb:",
    "mov rax, qword ptr gs:[0x30]",
    "ret",
);

/// Where the thread goes from the faulting instruction in wasm code: it
/// runs on that code's native stack, below its frames. wasmtime's handler
/// doesn't return if it was a trap.
extern "C" fn trap_stub(
    pc: usize,
    fp: usize,
    has_addr: usize,
    addr: usize,
    stack_base: usize,
    stack_limit: usize,
) -> ! {
    if stack_base != 0 {
        // Windows: the thread's stack, for the TEB (thread_stack_to_native).
        let tib = unsafe { watigo_windows_teb() } as *mut usize;
        unsafe {
            *tib.add(1) = stack_base;
            *tib.add(2) = stack_limit;
        }
    }
    let handler: TrapHandler =
        unsafe { core::mem::transmute(TRAP_HANDLER.load(Ordering::Acquire)) };
    handler(pc, fp, has_addr != 0, addr);
    let msg = alloc::format!("fault in wasm code at pc {pc:#x} that isn't a trap (address {addr:#x})");
    unsafe { crate::go::abort(msg.as_ptr(), msg.len(), 1) }
}

/// The registers of an interrupted thread, in the context the kernel passed
/// the signal handler (`ucontext_t`), or Windows the exception handler
/// (`CONTEXT`).
struct Context {
    /// aarch64: x0..x30, sp, pc. x86_64: the general registers, in the
    /// operating system's order (`X86`).
    regs: *mut usize,
    #[cfg(target_arch = "x86_64")]
    x86: &'static X86,
}

#[cfg(target_arch = "x86_64")]
struct X86 {
    rdi: usize,
    rsi: usize,
    rdx: usize,
    rcx: usize,
    r8: usize,
    r9: usize,
    r10: usize,
    r11: usize,
    rbp: usize,
    rsp: usize,
    rip: usize,
}

/// Linux: `mcontext_t.gregs` (`REG_*`).
#[cfg(target_arch = "x86_64")]
static X86_LINUX: X86 = X86 { rdi: 8, rsi: 9, rdx: 12, rcx: 14, r8: 0, r9: 1, r10: 2, r11: 3, rbp: 10, rsp: 15, rip: 16 };

/// macOS: `__darwin_x86_thread_state64`.
#[cfg(target_arch = "x86_64")]
static X86_DARWIN: X86 = X86 { rdi: 4, rsi: 5, rdx: 3, rcx: 2, r8: 8, r9: 9, r10: 10, r11: 11, rbp: 6, rsp: 7, rip: 16 };

/// Windows: `CONTEXT`, from `Rax`.
#[cfg(target_arch = "x86_64")]
static X86_WINDOWS: X86 = X86 { rdi: 7, rsi: 6, rdx: 2, rcx: 1, r8: 8, r9: 9, r10: 10, r11: 11, rbp: 5, rsp: 4, rip: 16 };

impl Context {
    unsafe fn new(os: usize, uctx: *mut u8) -> Context {
        // macOS: `uc_mcontext` is a pointer, at 48, to the exception state
        // (16 bytes) and then the thread state. Linux: the registers are in
        // the ucontext itself.
        let darwin_state = || unsafe { (*(uctx.add(48) as *const *mut u8)).add(16) };
        #[cfg(target_arch = "aarch64")]
        {
            let regs = match os {
                OS_DARWIN => darwin_state(),
                // `X0`, after `ContextFlags` and `Cpsr`.
                OS_WINDOWS => unsafe { uctx.add(8) },
                // `sigcontext.regs`, after the 128-byte signal mask, its
                // 16-byte alignment and `fault_address`.
                _ => unsafe { uctx.add(184) },
            };
            Context { regs: regs.cast() }
        }
        #[cfg(target_arch = "x86_64")]
        {
            match os {
                OS_DARWIN => Context { regs: darwin_state().cast(), x86: &X86_DARWIN },
                OS_WINDOWS => Context { regs: unsafe { uctx.add(0x78).cast() }, x86: &X86_WINDOWS },
                _ => Context { regs: unsafe { uctx.add(40).cast() }, x86: &X86_LINUX },
            }
        }
    }

    fn reg(&self, i: usize) -> *mut usize {
        unsafe { self.regs.add(i) }
    }

    fn pc(&self) -> usize {
        #[cfg(target_arch = "aarch64")]
        let i = 32;
        #[cfg(target_arch = "x86_64")]
        let i = self.x86.rip;
        unsafe { *self.reg(i) }
    }

    fn fp(&self) -> usize {
        #[cfg(target_arch = "aarch64")]
        let i = 29;
        #[cfg(target_arch = "x86_64")]
        let i = self.x86.rbp;
        unsafe { *self.reg(i) }
    }

    fn sp(&self) -> usize {
        #[cfg(target_arch = "aarch64")]
        let i = 31;
        #[cfg(target_arch = "x86_64")]
        let i = self.x86.rsp;
        unsafe { *self.reg(i) }
    }

    /// Makes the thread call `f(args)` when the signal returns, as if the
    /// interrupted instruction had called it, on the stack it was using:
    /// below its stack pointer and any red zone (128 bytes) under it.
    ///
    /// Nothing is written to that stack here. On Windows the exception
    /// dispatcher's records (this `CONTEXT` among them) are on it, just
    /// below the stack pointer, and the dispatcher runs there until the
    /// thread resumes. So on x86_64, where a call pushes its return address,
    /// the thread resumes at `watigo_trap_call`, which pushes it then.
    unsafe fn call(&self, f: usize, args: [usize; 6]) {
        #[cfg(target_arch = "aarch64")]
        unsafe {
            let sp = (*self.reg(31) - 128) & !15;
            for (i, a) in args.into_iter().enumerate() {
                *self.reg(i) = a;
            }
            *self.reg(30) = *self.reg(32); // the return address: the faulting pc
            *self.reg(31) = sp;
            *self.reg(32) = f;
        }
        #[cfg(target_arch = "x86_64")]
        unsafe {
            let x = self.x86;
            // watigo_trap_call pushes r11, leaving the stack 8 bytes past
            // 16-byte alignment with the return address on top, as a call
            // does, and jumps to r10.
            let sp = (*self.reg(x.rsp) - 128) & !15;
            for (i, a) in [x.rdi, x.rsi, x.rdx, x.rcx, x.r8, x.r9].into_iter().zip(args) {
                *self.reg(i) = a;
            }
            *self.reg(x.r11) = *self.reg(x.rip);
            *self.reg(x.r10) = f;
            *self.reg(x.rsp) = sp;
            *self.reg(x.rip) = watigo_trap_call as *const () as usize;
        }
    }
}

// The published code: its ranges, in slots read without locks. A slot's
// start is 0 when it's free and BUSY while it's being filled; a reader
// believes a range only if the start is the same after it reads the end.
// Segments of slots are allocated as needed and never freed.

const BUSY: usize = 1;
const SEGMENT_SLOTS: usize = 256;
const SEGMENTS: usize = 1024;

struct Slot {
    start: AtomicUsize,
    end: AtomicUsize,
}

type Segment = [Slot; SEGMENT_SLOTS];

static CODE: [AtomicPtr<Segment>; SEGMENTS] = [const { AtomicPtr::new(ptr::null_mut()) }; SEGMENTS];

/// The segments in use, allocating the next one if `grow`.
fn segments(grow: bool) -> impl Iterator<Item = &'static Segment> {
    CODE.iter().map_while(move |p| {
        let mut s = p.load(Ordering::Acquire);
        if s.is_null() && grow {
            let new = Box::into_raw(Box::new(
                [const { Slot { start: AtomicUsize::new(0), end: AtomicUsize::new(0) } }; SEGMENT_SLOTS],
            ));
            s = match p.compare_exchange(ptr::null_mut(), new, Ordering::AcqRel, Ordering::Acquire) {
                Ok(_) => new,
                Err(other) => {
                    drop(unsafe { Box::from_raw(new) });
                    other
                }
            };
        }
        unsafe { s.as_ref() }
    })
}

/// Records published code at `[start, start+len)`. False if there's no room.
pub fn add_code(start: usize, len: usize) -> bool {
    for slot in segments(true).flatten() {
        if slot.start.compare_exchange(0, BUSY, Ordering::Acquire, Ordering::Relaxed).is_ok() {
            slot.end.store(start + len, Ordering::Relaxed);
            slot.start.store(start, Ordering::Release);
            return true;
        }
    }
    false
}

/// Forgets the code `add_code` recorded at `start`.
pub fn remove_code(start: usize) {
    for slot in segments(false).flatten() {
        if slot.start.load(Ordering::Relaxed) == start {
            slot.start.store(BUSY, Ordering::Relaxed);
            slot.end.store(0, Ordering::Release);
            slot.start.store(0, Ordering::Release);
            return;
        }
    }
}

/// Whether `pc` is in published code. Safe in a signal handler.
fn in_code(pc: usize) -> bool {
    segments(false).flatten().any(|slot| {
        let start = slot.start.load(Ordering::Acquire);
        if start <= BUSY || pc < start {
            return false;
        }
        let end = slot.end.load(Ordering::Acquire);
        pc < end && slot.start.load(Ordering::Acquire) == start
    })
}
