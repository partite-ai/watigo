//! Parallel compilation (`WithParallelCompilation`): wasmtime's parallel
//! loops (`custom-parallel`, blob/patches/wasmtime-51-custom-parallel.patch)
//! run on native stacks Go provides.
//!
//! Go sets a compile call's worker count in its native stack's
//! `COMPILE_WORKERS_SLOT`. With one worker (the default), a loop runs right
//! here. With more, the blob exits to Go, which calls `wg_parallel_work` on
//! that many native stacks at once, this one included; each takes the next
//! job until none are left.

use crate::platform::{COMPILE_WORKERS_SLOT, stack_slot};
use core::ffi::c_void;
use core::sync::atomic::{AtomicUsize, Ordering};

/// One parallel loop: wasmtime's `work(ctx, i)` for each `i` in `0..n`.
pub struct Job {
    n: usize,
    ctx: *mut u8,
    work: unsafe extern "C" fn(*mut u8, usize),
    /// The next index to take.
    next: AtomicUsize,
}

#[unsafe(no_mangle)]
pub unsafe extern "C" fn wasmtime_parallel_run(n: usize, ctx: *mut u8, work: unsafe extern "C" fn(*mut u8, usize)) {
    let job = Job { n, ctx, work, next: AtomicUsize::new(0) };
    let workers = (unsafe { *stack_slot(COMPILE_WORKERS_SLOT) } as usize).min(n);
    if workers <= 1 {
        unsafe { wg_parallel_work(&job) };
    } else {
        // `job` stays on this native stack, which is suspended until every
        // worker has returned.
        unsafe { crate::go::parallel(&job as *const Job as *const c_void, workers) };
    }
}

/// Runs jobs of `job` until none are left. Go calls it on each worker's
/// native stack.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_parallel_work(job: *const Job) {
    let job = unsafe { &*job };
    loop {
        // Relaxed: Go orders the workers' writes before the loop's return.
        let i = job.next.fetch_add(1, Ordering::Relaxed);
        if i >= job.n {
            return;
        }
        unsafe { (job.work)(job.ctx, i) };
    }
}
