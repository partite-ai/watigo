//go:build arm64 && (darwin || linux || windows)

#include "go_asm.h"
#include "textflag.h"
#include "funcdata.h"

// Switching between Go and native code (the wasmtime blob and the wasm code
// it runs), without cgo. The stack switches themselves are the blob's
// (blob/src/go.rs), so Go code only ever runs on goroutine stacks:
//
//   - Native code runs on its own native stack.
//   - enterNative jumps to the blob's wg_enter, which switches to the native
//     stack, calls the native function, switches back to the goroutine stack
//     and returns.
//   - When native code calls one of Go's services (an exit), the blob's exit
//     stub saves the native callee-saved registers on the native stack,
//     switches to the goroutine stack and jumps to exitToGo. exitToGo
//     continues in nativeExit, which looks to Go like a call made by the Go
//     function that entered native code. nativeExit calls exitNative (Go),
//     then jumps to the blob's wg_resume, which switches back and returns
//     from the exit stub into native code.
//   - When the native function returns, enterNative returns to its caller,
//     through nativeExit if the call was resumed after an exit: exitNative
//     must then leave syscall mode (syscall_mode.go).
//
// So every native call into an exit stub is matched by a return from it,
// and every Go call by a return: the CPU's return-address predictor stays
// in step. (Exits that "returned" from enterNative to Go and resumed native
// code with another return would mispredict three returns per host call.)
//
// Go code never runs on a native stack because Go's Windows profiler finds
// a thread's goroutine by its stack pointer. A sample of Go code running on
// a native stack found none and crashed the runtime.

// func enterNative(c *callCtx)
TEXT ·enterNative(SB),NOSPLIT|NOFRAME,$0-8
	MOVD	c+0(FP), R19
	MOVD	RSP, R8
	MOVD	R8, callCtx_goSP(R19)
	MOVD	R29, callCtx_goFP(R19)
	MOVD	R30, callCtx_goLR(R19)
	MOVD	g, callCtx_g(R19)
	MOVD	callCtx_fn(R19), R8
	MOVD	callCtx_a0(R19), R0
	MOVD	callCtx_a1(R19), R1
	MOVD	callCtx_a2(R19), R2
	MOVD	callCtx_a3(R19), R3
	MOVD	callCtx_a4(R19), R4
	MOVD	callCtx_a5(R19), R5
	MOVD	callCtx_stackTop(R19), R9
	MOVD	·nativeEnter(SB), R10
	CALL	(R10)
	// Returned, on the goroutine stack. R19 is callee-saved, so it still
	// holds the context.
	MOVD	R0, callCtx_ret(R19)
	MOVD	ZR, callCtx_status(R19)
	MOVBU	callCtx_resumed(R19), R8
	CBNZ	R8, exited
	MOVD	callCtx_goFP(R19), R29
	MOVD	callCtx_goLR(R19), R30
	MOVD	callCtx_g(R19), g
	RET
exited:
	B	toGo<>(SB)

// exitToGo is where the blob's exit stubs jump, on the goroutine stack
// (blob/src/go.rs): R9 = exit kind, R0-R7 = the call's arguments, R10 = the
// native stack pointer, R19 = context.
TEXT exitToGo<>(SB),NOSPLIT|NOFRAME,$0
	MOVD	R9, callCtx_kind(R19)
	MOVD	R0, callCtx_x0(R19)
	MOVD	R1, callCtx_x1(R19)
	MOVD	R2, callCtx_x2(R19)
	MOVD	R3, callCtx_x3(R19)
	MOVD	R4, callCtx_x4(R19)
	MOVD	R5, callCtx_x5(R19)
	MOVD	R6, callCtx_x6(R19)
	MOVD	R7, callCtx_x7(R19)
	MOVD	R10, callCtx_nativeSP(R19)
	MOVD	$1, R8
	MOVD	R8, callCtx_status(R19)
	B	toGo<>(SB)

// toGo restores the goroutine stack as enterNative's caller left it (SP,
// FP, LR and g as they were at its call) and continues in nativeExit, which
// so looks called from there. R19 = context.
//
// toGo is a stack switch, like the runtime's gogo: frameless, it installs
// the destination stack's saved frame pointer and link register, which are
// adjacent in the context (goFP, goLR), with one LDP. go vet's framepointer check,
// a heuristic that exempts only package runtime, reports that as clobbering
// the frame pointer; CI runs vet with -framepointer=false.
TEXT toGo<>(SB),NOSPLIT|NOFRAME,$0
	MOVD	callCtx_goSP(R19), R8
	MOVD	R8, RSP
	LDP	callCtx_goFP(R19), (R29, R30)
	MOVD	callCtx_g(R19), g
	B	nativeExit<>(SB)

// nativeExit runs an exit's Go side (exitNative) on the goroutine stack. It
// has a real frame, so Go can unwind, scan and move the stack through it
// while exitNative runs. R19 = context.
TEXT nativeExit<>(SB),NOSPLIT,$64-0
	NO_LOCAL_POINTERS
	MOVD	R19, 24(RSP)
	// Where the next exit or the return goes, as of now: a nested call made
	// while exitNative runs overwrites the context's copy, and the stack may
	// move.
	MOVD	callCtx_goSP(R19), R8
	MOVD	R8, 32(RSP)
	MOVD	callCtx_goFP(R19), R8
	MOVD	R8, 40(RSP)
	MOVD	callCtx_goLR(R19), R8
	MOVD	R8, 48(RSP)
	MOVD	RSP, R8
	MOVD	R8, 56(RSP)
	MOVD	R19, 8(RSP)
	CALL	·exitNative(SB)
	MOVBU	16(RSP), R9 // back into native code?
	MOVD	24(RSP), R19
	MOVD	RSP, R8
	MOVD	56(RSP), R10
	SUB	R10, R8, R10 // how far the goroutine stack moved
	MOVD	32(RSP), R8
	ADD	R10, R8
	MOVD	R8, callCtx_goSP(R19)
	MOVD	40(RSP), R8
	ADD	R10, R8
	MOVD	R8, callCtx_goFP(R19)
	MOVD	48(RSP), R8
	MOVD	R8, callCtx_goLR(R19)
	CBZ	R9, returned
	// Back into native code: the blob's wg_resume switches to the native
	// stack and returns from the exit stub, with the exit's result.
	MOVD	callCtx_ret(R19), R0
	MOVD	callCtx_nativeSP(R19), R8
	MOVD	·nativeResume(SB), R9
	JMP	(R9)
returned:
	RET // to enterNative's caller

// func exitEntry() uintptr
TEXT ·exitEntry(SB),NOSPLIT,$0-8
	MOVD	$exitToGo<>(SB), R0
	MOVD	R0, ret+0(FP)
	RET

// func cacheSync(start, end uintptr)
// Makes stores to [start, end) visible to instruction fetch. Line sizes come
// from dcacheLine/icacheLine (powers of two).
TEXT ·cacheSync(SB),NOSPLIT,$0-16
	MOVD	start+0(FP), R0
	MOVD	end+8(FP), R1
	MOVD	·dcacheLine(SB), R3
	SUB	$1, R3, R4
	BIC	R4, R0, R2
dcloop:
	CMP	R1, R2
	BHS	dcdone
	WORD	$0xd50b7b22	// DC CVAU, X2
	ADD	R3, R2, R2
	B	dcloop
dcdone:
	WORD	$0xd5033b9f	// DSB ISH
	MOVD	·icacheLine(SB), R3
	SUB	$1, R3, R4
	BIC	R4, R0, R2
icloop:
	CMP	R1, R2
	BHS	icdone
	WORD	$0xd50b7522	// IC IVAU, X2
	ADD	R3, R2, R2
	B	icloop
icdone:
	WORD	$0xd5033b9f	// DSB ISH
	WORD	$0xd5033fdf	// ISB
	RET
