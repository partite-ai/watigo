//! Calls between Go and the blob: the stack switches, the blob's side of
//! internal/rt/asm_*.s (read that first).
//!
//! Native code (the blob and the wasm code it runs) runs on native stacks
//! that Go provides, and Go code on goroutine stacks. Every switch between
//! the two is made here, in the blob, so no Go code ever runs on a native
//! stack. Go's Windows profiler finds a thread's goroutine by its stack
//! pointer, and crashed on a sample of Go code with its stack pointer on a
//! native stack.
//!
//! - `wg_enter`: Go's `enterNative` jumps here to call a native function.
//!   It switches to the native stack and calls the function. When the
//!   function returns, it switches back to the goroutine stack at the call
//!   context's `goSP` (which follows the goroutine stack when it moves) and
//!   jumps back into Go.
//! - The exits (`mmap`, `host_call`, ...): native code calls Go's services
//!   through these stubs. A stub saves the callee-saved registers on the
//!   native stack and switches to the goroutine stack. It then jumps to Go's
//!   exit entry (`HostTable::go_exit`) with the exit's kind, its arguments
//!   and the native stack pointer in registers.
//! - `wg_resume`: Go jumps here to return from an exit. It switches back to
//!   the native stack, restores the registers and returns from the stub.
//!
//! Every call made here is matched by a return, so the CPU's return-address
//! predictor stays in step. The jumps between Go and the blob are plain
//! indirect jumps.

use core::ffi::c_void;
use core::sync::atomic::AtomicU32;
use wasmtime::ValRaw;

use crate::platform::{CALL_CTX_OFFSET, NATIVE_STACK_SIZE};
use crate::{HOST, HostTable};

/// The call context's `goSP`, its first field (internal/rt/blob.go).
const CTX_GO_SP: usize = 0;

/// Exit kinds, as Go's `exit*` constants.
const EXIT_MMAP: usize = 1;
const EXIT_MUNMAP: usize = 2;
const EXIT_PUBLISH: usize = 3;
const EXIT_UNPUBLISH: usize = 4;
const EXIT_HOST_CALL: usize = 5;
const EXIT_ABORT: usize = 6;
const EXIT_VM: usize = 7;
const EXIT_PARALLEL: usize = 8;
const EXIT_WAIT: usize = 9;
const EXIT_WAKE: usize = 10;

unsafe extern "C" {
    /// Maps `size` bytes of zeroed read/write memory; null on failure.
    #[link_name = "watigo_exit_mmap"]
    pub fn mmap(size: usize) -> *mut u8;
    #[link_name = "watigo_exit_munmap"]
    pub fn munmap(ptr: *mut u8, size: usize);
    /// Makes code read+execute and synchronizes the instruction cache.
    #[link_name = "watigo_exit_publish"]
    pub fn publish(ptr: *const u8, len: usize) -> i32;
    #[link_name = "watigo_exit_unpublish"]
    pub fn unpublish(ptr: *const u8, len: usize) -> i32;
    /// Calls host function `func_id` of store `store_id`: a core one with
    /// `vals`, a component one with `frame` (`component::HostCallFrame`).
    /// Returns 0 on success, nonzero if the host function failed.
    #[link_name = "watigo_exit_host_call"]
    pub fn host_call(frame: *mut c_void, store_id: u64, func_id: u64, vals: *mut ValRaw, nvals: usize) -> i32;
    /// Reports a panic, and ends the process: Go never returns. `fault` is
    /// nonzero when compiled code accessed memory it can't have been
    /// allowed to, which Go's message says.
    #[link_name = "watigo_exit_abort"]
    pub fn abort(msg: *const u8, len: usize, fault: usize) -> !;
    /// Virtual memory for wasmtime's `Mmap`: operation `op` (`platform::VM_*`)
    /// on `size` bytes at `ptr` with protection `prot` (`WASMTIME_PROT_*`
    /// bits). `VM_MAP` returns the new mapping's address, or 0 on failure;
    /// the others return 0 on success.
    #[link_name = "watigo_exit_vm"]
    pub fn vm(op: usize, ptr: *mut u8, size: usize, prot: usize) -> usize;
    /// Runs `wg_parallel_work(job)` on `workers` native stacks at once, this
    /// one included, and returns when all have returned.
    #[cfg(feature = "compiler")]
    #[link_name = "watigo_exit_parallel"]
    pub fn parallel(job: *const c_void, workers: usize);
    /// Blocks until `wake(word)`, unless `*word` is no longer `val`
    /// (`platform::Mutex`). It may also return early: the caller checks again.
    #[link_name = "watigo_exit_wait"]
    pub fn wait(word: *const AtomicU32, val: u32);
    /// Wakes one thread blocked in `wait(word)`, if any.
    #[link_name = "watigo_exit_wake"]
    pub fn wake(word: *const AtomicU32);
}

// aarch64. wg_enter: x0-x5 = the arguments, x8 = the function, x9 = the top
// of the native stack, x19 = the call context, x30 = where to go back to in
// Go. x19 and x20 are callee-saved, so they survive the call. Exits: x9 =
// the kind, x0-x7 = the arguments; to Go, x10 = the native stack pointer and
// x19 = the call context. wg_resume: x0 = the result, x8 = the native stack
// pointer.
//
// The exit frame (160 bytes) holds x29, x30, x19-x27 and d8-d15. It doesn't
// hold x28: native code never changes it (the blob is built with
// +reserve-x28; Cranelift and Winch are patched to reserve it), and it stays
// the goroutine's g, which Go's signal handler reads from it on linux.
#[cfg(target_arch = "aarch64")]
core::arch::global_asm!(
    ".globl wg_enter",
    ".type wg_enter, %function",
    ".p2align 2",
    "wg_enter:",
    "mov x20, x30",
    "mov sp, x9",
    "mov x29, xzr",
    "blr x8",
    "ldr x9, [x19, #{go_sp}]",
    "mov sp, x9",
    "ret x20",
    "",
    ".globl wg_resume",
    ".type wg_resume, %function",
    ".p2align 2",
    "wg_resume:",
    "mov sp, x8",
    "ldp x29, x30, [sp]",
    "ldp x19, x20, [sp, #16]",
    "ldp x21, x22, [sp, #32]",
    "ldp x23, x24, [sp, #48]",
    "ldp x25, x26, [sp, #64]",
    "ldr x27, [sp, #80]",
    "ldp d8, d9, [sp, #96]",
    "ldp d10, d11, [sp, #112]",
    "ldp d12, d13, [sp, #128]",
    "ldp d14, d15, [sp, #144]",
    "add sp, sp, #160",
    "ret",
    "",
    ".p2align 2",
    "watigo_exit:",
    "sub sp, sp, #160",
    "stp x29, x30, [sp]",
    "stp x19, x20, [sp, #16]",
    "stp x21, x22, [sp, #32]",
    "stp x23, x24, [sp, #48]",
    "stp x25, x26, [sp, #64]",
    "str x27, [sp, #80]",
    "stp d8, d9, [sp, #96]",
    "stp d10, d11, [sp, #112]",
    "stp d12, d13, [sp, #128]",
    "stp d14, d15, [sp, #144]",
    "mov x10, sp",
    // The call context, in the header of the owning thread's main native
    // stack: a fiber stack's first word points to it.
    "and x19, x10, #{stack_mask}",
    "ldr x19, [x19]",
    "add x19, x19, #{ctx}",
    "ldr x11, [x19, #{go_sp}]",
    "mov sp, x11",
    "adrp x11, {host}",
    "add x11, x11, :lo12:{host}",
    "ldr x11, [x11, #{go_exit}]",
    "br x11",
    "",
    ".macro watigo_exit_stub name, kind",
    ".globl \\name",
    ".hidden \\name",
    ".type \\name, %function",
    ".p2align 2",
    "\\name:",
    "mov x9, #\\kind",
    "b watigo_exit",
    ".endm",
    "watigo_exit_stub watigo_exit_mmap, {mmap}",
    "watigo_exit_stub watigo_exit_munmap, {munmap}",
    "watigo_exit_stub watigo_exit_publish, {publish}",
    "watigo_exit_stub watigo_exit_unpublish, {unpublish}",
    "watigo_exit_stub watigo_exit_host_call, {host_call}",
    "watigo_exit_stub watigo_exit_abort, {abort}",
    "watigo_exit_stub watigo_exit_vm, {vm}",
    "watigo_exit_stub watigo_exit_parallel, {parallel}",
    "watigo_exit_stub watigo_exit_wait, {wait}",
    "watigo_exit_stub watigo_exit_wake, {wake}",
    go_sp = const CTX_GO_SP,
    stack_mask = const !(NATIVE_STACK_SIZE - 1),
    ctx = const CALL_CTX_OFFSET,
    host = sym HOST,
    go_exit = const core::mem::offset_of!(HostTable, go_exit),
    mmap = const EXIT_MMAP,
    munmap = const EXIT_MUNMAP,
    publish = const EXIT_PUBLISH,
    unpublish = const EXIT_UNPUBLISH,
    host_call = const EXIT_HOST_CALL,
    abort = const EXIT_ABORT,
    vm = const EXIT_VM,
    parallel = const EXIT_PARALLEL,
    wait = const EXIT_WAIT,
    wake = const EXIT_WAKE,
);

// x86_64. wg_enter: rdi, rsi, rdx, rcx, r8, r9 = the arguments, rax = the
// function, r10 = the top of the native stack, r12 = the call context, rbx =
// where to go back to in Go. rbx and r12 are callee-saved, so they survive
// the call. Exits: r11 = the kind, rdi-r9 = the arguments; to Go, r10 = the
// native stack pointer and r12 = the call context. wg_resume: rax = the
// result, r10 = the native stack pointer.
//
// The exit frame (56 bytes, which keeps calls nested below it 16-byte
// aligned) holds rbx, rbp and r12-r15, below the stub's return address.
#[cfg(target_arch = "x86_64")]
core::arch::global_asm!(
    ".globl wg_enter",
    ".type wg_enter, @function",
    "wg_enter:",
    "mov rsp, r10",
    "xor ebp, ebp",
    "call rax",
    "mov rsp, qword ptr [r12 + {go_sp}]",
    "jmp rbx",
    "",
    ".globl wg_resume",
    ".type wg_resume, @function",
    "wg_resume:",
    "mov rsp, r10",
    "mov rbx, qword ptr [rsp]",
    "mov rbp, qword ptr [rsp + 8]",
    "mov r12, qword ptr [rsp + 16]",
    "mov r13, qword ptr [rsp + 24]",
    "mov r14, qword ptr [rsp + 32]",
    "mov r15, qword ptr [rsp + 40]",
    "add rsp, 56",
    "ret",
    "",
    "watigo_exit:",
    "sub rsp, 56",
    "mov qword ptr [rsp], rbx",
    "mov qword ptr [rsp + 8], rbp",
    "mov qword ptr [rsp + 16], r12",
    "mov qword ptr [rsp + 24], r13",
    "mov qword ptr [rsp + 32], r14",
    "mov qword ptr [rsp + 40], r15",
    "mov r10, rsp",
    // The call context, in the header of the owning thread's main native
    // stack: a fiber stack's first word points to it.
    "mov r12, rsp",
    "and r12, {stack_mask}",
    "mov r12, qword ptr [r12]",
    "add r12, {ctx}",
    "mov rsp, qword ptr [r12 + {go_sp}]",
    "jmp qword ptr [rip + {host} + {go_exit}]",
    "",
    ".macro watigo_exit_stub name, kind",
    ".globl \\name",
    ".hidden \\name",
    ".type \\name, @function",
    "\\name:",
    "mov r11d, \\kind",
    "jmp watigo_exit",
    ".endm",
    "watigo_exit_stub watigo_exit_mmap, {mmap}",
    "watigo_exit_stub watigo_exit_munmap, {munmap}",
    "watigo_exit_stub watigo_exit_publish, {publish}",
    "watigo_exit_stub watigo_exit_unpublish, {unpublish}",
    "watigo_exit_stub watigo_exit_host_call, {host_call}",
    "watigo_exit_stub watigo_exit_abort, {abort}",
    "watigo_exit_stub watigo_exit_vm, {vm}",
    "watigo_exit_stub watigo_exit_parallel, {parallel}",
    "watigo_exit_stub watigo_exit_wait, {wait}",
    "watigo_exit_stub watigo_exit_wake, {wake}",
    go_sp = const CTX_GO_SP,
    stack_mask = const !(NATIVE_STACK_SIZE - 1) as isize,
    ctx = const CALL_CTX_OFFSET,
    host = sym HOST,
    go_exit = const core::mem::offset_of!(HostTable, go_exit),
    mmap = const EXIT_MMAP,
    munmap = const EXIT_MUNMAP,
    publish = const EXIT_PUBLISH,
    unpublish = const EXIT_UNPUBLISH,
    host_call = const EXIT_HOST_CALL,
    abort = const EXIT_ABORT,
    vm = const EXIT_VM,
    parallel = const EXIT_PARALLEL,
    wait = const EXIT_WAIT,
    wake = const EXIT_WAKE,
);
