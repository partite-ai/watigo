//go:build amd64 && (darwin || linux || windows)

#include "go_asm.h"
#include "textflag.h"
#include "funcdata.h"

// Switching between Go and native code on amd64; the same model as
// asm_arm64.s (read that first). Differences:
//
//   - Native code uses the System V ABI: arguments in DI, SI, DX, CX, R8, R9,
//     result in AX, callee-saved BX, BP, R12-R15.
//   - Go's g lives in TLS on amd64 (R14 is only a cache of it in ABIInternal
//     code, reloaded from TLS after every call to these ABI0 functions, and
//     Go's signal handler also reads it from TLS), so native code may use
//     every register; there is no x28-style reservation.
//   - The Go return address is on the Go stack, at goSP, so there is no goLR.
//   - enterNative jumps to wg_enter rather than calling it, with where to go
//     back to (fromNative) in BX: a call would push its return address on
//     the goroutine stack, where nativeExit's frame goes.

// func enterNative(c *callCtx)
TEXT ·enterNative(SB),NOSPLIT|NOFRAME,$0-8
	MOVQ	c+0(FP), R12
	MOVQ	SP, callCtx_goSP(R12)
	MOVQ	BP, callCtx_goFP(R12)
	MOVQ	callCtx_fn(R12), AX
	MOVQ	callCtx_a0(R12), DI
	MOVQ	callCtx_a1(R12), SI
	MOVQ	callCtx_a2(R12), DX
	MOVQ	callCtx_a3(R12), CX
	MOVQ	callCtx_a4(R12), R8
	MOVQ	callCtx_a5(R12), R9
	MOVQ	callCtx_stackTop(R12), R10 // 16-byte aligned
	LEAQ	fromNative<>(SB), BX
	MOVQ	·nativeEnter(SB), R11
	JMP	R11

// fromNative is where wg_enter jumps back to when the native function
// returns, on the goroutine stack at goSP: AX = its result. R12 is
// callee-saved, so it still holds the context. Like toGo, it installs the
// goroutine stack's frame pointer, which go vet reports (see toGo).
TEXT fromNative<>(SB),NOSPLIT|NOFRAME,$0
	MOVQ	AX, callCtx_ret(R12)
	MOVQ	$0, callCtx_status(R12)
	CMPB	callCtx_resumed(R12), $0
	JNE	exited
	MOVQ	callCtx_goFP(R12), BP
	RET	// to enterNative's caller
exited:
	JMP	toGo<>(SB)

// exitToGo is where the blob's exit stubs jump, on the goroutine stack
// (blob/src/go.rs): R11 = exit kind, DI, SI, DX, CX, R8, R9 = the call's
// arguments, R10 = the native stack pointer, R12 = context.
TEXT exitToGo<>(SB),NOSPLIT|NOFRAME,$0
	MOVQ	R11, callCtx_kind(R12)
	MOVQ	DI, callCtx_x0(R12)
	MOVQ	SI, callCtx_x1(R12)
	MOVQ	DX, callCtx_x2(R12)
	MOVQ	CX, callCtx_x3(R12)
	MOVQ	R8, callCtx_x4(R12)
	MOVQ	R9, callCtx_x5(R12)
	MOVQ	R10, callCtx_nativeSP(R12)
	MOVQ	$1, callCtx_status(R12)
	JMP	toGo<>(SB)

// toGo restores the goroutine stack as enterNative's caller left it (SP,
// pointing at the return address, and BP) and continues in nativeExit,
// which so looks called from there. R12 = context.
//
// toGo is a stack switch, like the runtime's gogo: frameless, it installs
// the destination stack's saved frame pointer. go vet's framepointer check,
// a heuristic that exempts only package runtime, reports that as clobbering
// the frame pointer; CI runs vet with -framepointer=false.
TEXT toGo<>(SB),NOSPLIT|NOFRAME,$0
	MOVQ	callCtx_goSP(R12), SP
	MOVQ	callCtx_goFP(R12), BP
	JMP	nativeExit<>(SB)

// nativeExit runs an exit's Go side (exitNative) on the goroutine stack. It
// has a real frame, so Go can unwind, scan and move the stack through it
// while exitNative runs. R12 = context.
TEXT nativeExit<>(SB),NOSPLIT,$48-0
	NO_LOCAL_POINTERS
	MOVQ	R12, 16(SP)
	// Where the next exit or the return goes, as of now: a nested call made
	// while exitNative runs overwrites the context's copy, and the stack may
	// move.
	MOVQ	callCtx_goSP(R12), AX
	MOVQ	AX, 24(SP)
	MOVQ	callCtx_goFP(R12), AX
	MOVQ	AX, 32(SP)
	MOVQ	SP, 40(SP)
	MOVQ	R12, 0(SP)
	CALL	·exitNative(SB)
	MOVBLZX	8(SP), R9 // back into native code?
	MOVQ	16(SP), R12
	MOVQ	SP, AX
	SUBQ	40(SP), AX // how far the goroutine stack moved
	MOVQ	24(SP), BX
	ADDQ	AX, BX
	MOVQ	BX, callCtx_goSP(R12)
	MOVQ	32(SP), BX
	ADDQ	AX, BX
	MOVQ	BX, callCtx_goFP(R12)
	TESTQ	R9, R9
	JZ	returned
	// Back into native code: the blob's wg_resume switches to the native
	// stack and returns from the exit stub, with the exit's result.
	MOVQ	callCtx_ret(R12), AX
	MOVQ	callCtx_nativeSP(R12), R10
	MOVQ	·nativeResume(SB), R11
	JMP	R11
returned:
	RET // to enterNative's caller

// func exitEntry() uintptr
TEXT ·exitEntry(SB),NOSPLIT,$0-8
	LEAQ	exitToGo<>(SB), AX
	MOVQ	AX, ret+0(FP)
	RET

// func flushICache(start, end uintptr)
// x86 keeps instruction fetch coherent with stores; the mprotect system call
// that publishes code is serializing.
TEXT ·flushICache(SB),NOSPLIT,$0-16
	RET

// func cpuid(eaxArg, ecxArg uint32) (eax, ebx, ecx, edx uint32)
TEXT ·cpuid(SB),NOSPLIT,$0-24
	MOVL	eaxArg+0(FP), AX
	MOVL	ecxArg+4(FP), CX
	CPUID
	MOVL	AX, eax+8(FP)
	MOVL	BX, ebx+12(FP)
	MOVL	CX, ecx+16(FP)
	MOVL	DX, edx+20(FP)
	RET

// func xgetbv0() uint32 (low half of XCR0)
TEXT ·xgetbv0(SB),NOSPLIT,$0-4
	MOVL	$0, CX
	BYTE	$0x0f; BYTE $0x01; BYTE $0xd0 // XGETBV
	MOVL	AX, ret+0(FP)
	RET
