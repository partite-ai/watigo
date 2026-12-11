//! `memcpy`, `memmove` and `memset` for aarch64.
//!
//! `-Zbuild-std` with `compiler-builtins-mem` supplies generic versions that
//! copy 8 bytes per iteration, and a byte at a time when the source is
//! misaligned. Every copy in the image goes through these, including the ones
//! LLVM emits for moving large values, so they matter: they were most of the
//! time of a component host call. These are strong definitions; the
//! `compiler_builtins` ones are weak.
//!
//! Small sizes use overlapping loads from both ends, issued before any store,
//! so `memcpy` with size <= 32 is also a correct `memmove`. Larger copies move
//! 32 bytes per iteration with SIMD pairs.

core::arch::global_asm!(
    r#"
    .text
    .p2align 4
    .globl memcpy
    .type memcpy, %function
memcpy:
    add     x4, x1, x2          // src end
    add     x5, x0, x2          // dst end
    cmp     x2, #16
    b.hi    1f
    // 0..16 bytes
    cmp     x2, #8
    b.lo    2f
    ldr     x6, [x1]
    ldur    x7, [x4, #-8]
    str     x6, [x0]
    stur    x7, [x5, #-8]
    ret
2:  cmp     x2, #4
    b.lo    3f
    ldr     w6, [x1]
    ldur    w7, [x4, #-4]
    str     w6, [x0]
    stur    w7, [x5, #-4]
    ret
3:  cbz     x2, 4f
    lsr     x3, x2, #1
    ldrb    w6, [x1]
    ldurb   w7, [x4, #-1]
    ldrb    w8, [x1, x3]
    strb    w6, [x0]
    strb    w8, [x0, x3]
    sturb   w7, [x5, #-1]
4:  ret
1:  cmp     x2, #32
    b.hi    5f
    // 17..32 bytes
    ldr     q0, [x1]
    ldur    q1, [x4, #-16]
    str     q0, [x0]
    stur    q1, [x5, #-16]
    ret
5:  // > 32 bytes, forwards: 32 per iteration, then the last 32 (overlapping).
    ldp     q2, q3, [x4, #-32]
    mov     x3, x0
6:  ldp     q0, q1, [x1], #32
    stp     q0, q1, [x3], #32
    sub     x2, x2, #32
    cmp     x2, #32
    b.hi    6b
    stp     q2, q3, [x5, #-32]
    ret
    .size memcpy, . - memcpy

    .p2align 4
    .globl memmove
    .type memmove, %function
memmove:
    // Forwards is safe unless dst lies inside (src, src+n).
    sub     x3, x0, x1
    cmp     x3, x2
    b.hs    memcpy
    cmp     x2, #32
    b.ls    memcpy          // small sizes load everything first
    // Backwards: the first 32 bytes are loaded up front and stored last.
    ldp     q2, q3, [x1]
    add     x4, x1, x2
    add     x5, x0, x2
7:  ldp     q0, q1, [x4, #-32]!
    stp     q0, q1, [x5, #-32]!
    sub     x2, x2, #32
    cmp     x2, #32
    b.hi    7b
    stp     q2, q3, [x0]
    ret
    .size memmove, . - memmove

    .p2align 4
    .globl memset
    .type memset, %function
memset:
    dup     v0.16b, w1
    add     x5, x0, x2
    cmp     x2, #16
    b.hi    1f
    fmov    x6, d0
    cmp     x2, #8
    b.lo    2f
    str     x6, [x0]
    stur    x6, [x5, #-8]
    ret
2:  cmp     x2, #4
    b.lo    3f
    str     w6, [x0]
    stur    w6, [x5, #-4]
    ret
3:  cbz     x2, 4f
    lsr     x3, x2, #1
    strb    w6, [x0]
    strb    w6, [x0, x3]
    sturb   w6, [x5, #-1]
4:  ret
1:  cmp     x2, #32
    b.hi    5f
    str     q0, [x0]
    stur    q0, [x5, #-16]
    ret
5:  mov     v1.16b, v0.16b
    mov     x3, x0
6:  stp     q0, q1, [x3], #32
    sub     x2, x2, #32
    cmp     x2, #32
    b.hi    6b
    stp     q0, q1, [x5, #-32]
    ret
    .size memset, . - memset
"#
);

/// For tests: `memmove`/`memset` exactly as the image uses them.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn wg_test_mem(op: usize, dst: *mut u8, src: *const u8, n: usize) {
    unsafe extern "C" {
        fn memcpy(d: *mut u8, s: *const u8, n: usize) -> *mut u8;
        fn memmove(d: *mut u8, s: *const u8, n: usize) -> *mut u8;
        fn memset(d: *mut u8, c: i32, n: usize) -> *mut u8;
    }
    unsafe {
        match op {
            0 => {
                memcpy(dst, src, n);
            }
            1 => {
                memmove(dst, src, n);
            }
            _ => {
                memset(dst, src as usize as i32, n);
            }
        }
    }
}
