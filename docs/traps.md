# Traps and signals

wasm code traps the way it does in default wasmtime: by faulting. An access past the end of a linear memory hits inaccessible memory, a trap instruction raises an illegal-instruction fault, and the OS delivers a signal (on Windows, an exception). The blob's handler turns a fault in wasm code into a wasmtime trap, which the call into wasm returns as a `*watigo.Trap` ([core.md](core.md) has the API). Every other fault goes to Go's own handler, as if watigo weren't there.

This doc covers how that works on darwin, linux and windows, the guard regions, stack overflow, what ends the process, and the mode without signal handlers. The code is `blob/src/signals.rs` and `internal/rt/signals_*.go`; the tests are in `signals_test.go`.

## What traps how

| Trap | How compiled code raises it |
|---|---|
| Out-of-bounds access to a 32-bit memory | a fault in the memory's 4 GiB reservation or the 32 MiB guard region after it: SIGSEGV (SIGBUS on macOS), an access violation on Windows |
| `unreachable`, table bounds, null or mistyped indirect calls, integer overflow, bad float-to-int conversions, 64-bit memories' bounds | a check in compiled code, which executes a trap instruction (SIGILL; an illegal-instruction exception on Windows), or for null references and some bounds checks loads from address zero, which faults like an out-of-bounds access |
| Integer division by zero | arm64: a check and a trap instruction. amd64: the division faults, SIGFPE (an integer-division exception on Windows) |
| Stack overflow | a stack-limit check in the function's prologue and a trap instruction (see [Stack overflow](#stack-overflow)) |
| Interrupt (the call's context ended) | the epoch callback, no fault ([runtime.md](runtime.md#the-execution-model-syscall-mode)) |
| A host function's error or panic | Go returns it from the host call, and wasmtime raises the trap, no fault |

wasmtime knows from each function's trap table which instructions may trap and with what code, so the faulting pc tells it the trap.

Faulting is what makes 32-bit memories' bounds checks free: compiled code loads and stores with no check, and the reservation and guard region catch everything that is out of bounds. It also makes compiled code much smaller and quicker to compile. Precompiling a 16 MB wasip1 module (wasm-tools) with Cranelift on one thread of an Apple M4 Pro takes 5.3 s and makes a 39 MB artifact with signals-based traps, against 11.5 s and 74 MB without ([below](#without-signal-handlers-watigo_signal_traps0)).

## Installing the handlers

When the blob loads (`rt.Load`), before any engine exists, Go installs the blob's handler for the signals wasm code raises: SIGSEGV, SIGBUS and SIGILL, and on amd64 SIGFPE.

- Go reads its own handler for each signal and gives them all to the blob (`wg_signals_init`), which keeps them to call later.
- Go then installs the blob's `wg_signal` in their place, with the same flags and mask as Go's: `SA_ONSTACK` among them, so the handler runs on the thread's signal stack, and on Linux Go's `SA_RESTORER` trampoline.
- **Linux** installs them with the `rt_sigaction` system call (`syscall.RawSyscall6`).
- **macOS** calls libc's `sigaction`, as Go itself does and as golang.org/x/sys/unix calls libc: a dynamically imported symbol (`//go:cgo_import_dynamic`) called through an assembly trampoline with `syscall.rawSyscall`. libc supplies the trampoline the kernel returns from a handler through.
- **Windows** adds the blob's vectored exception handler and a vectored continue handler, each at the front of its list, with kernel32's `AddVectoredExceptionHandler` and `AddVectoredContinueHandler` (see [Windows](#windows)).

If Go has no handler installed for one of the signals (it is `SIG_DFL` or `SIG_IGN`), the blob installs nothing, and engines don't use signals-based traps: a fault that isn't wasm's would have nowhere to go.

This is the arrangement the `os/signal` documentation asks of non-Go code that handles synchronous signals: keep Go's handler and its flags, and call it for the faults that aren't yours. `os/signal`'s `Notify`, `Ignore` and `Reset` don't reinstall handlers for these signals, so they leave the blob's in place. Other non-Go code in the process that installs its own handler for them afterwards, such as a C library linked with cgo, replaces the blob's, and traps in wasm then crash the process.

## The handler

The handler only decides, and redirects. For a signal:

1. If another process sent it (`kill`, `tgkill`, `sigqueue`), it isn't a fault, even if it interrupted wasm code: the handler tells by `si_code`, as Go's own handler does, and passes it to Go.
2. If the interrupted pc isn't in published wasm code, it passes the signal to Go's handler. Deciding that reads the blob's own table of published code ranges, which is kept without locks: wasmtime's code registry has a lock, which the faulting thread may hold.
3. Otherwise it rewrites the interrupted context so that, when the handler returns, the thread calls `trap_stub` on the native stack it was running on, as if the faulting instruction had called it, with the pc, frame pointer and faulting address as arguments. Only registers change: the new stack pointer is below the old one and its red zone, and nothing is written to the stack. (On amd64, where a call pushes its return address, the thread resumes at `watigo_trap_call`, which pushes it and jumps to the stub.)

When the handler returns, the kernel restores the thread's context, and its signal mask with it. The thread then runs `trap_stub` in ordinary context, on the native stack: wasmtime's trap handling there can find its per-stack state from the stack pointer, allocate, and unwind. wasmtime checks the pc against the code's trap tables and unwinds to the entry of the call into wasm, which returns the trap. (wasmtime itself does the same on macOS, with Mach exception ports.)

Because the handler returns through the kernel rather than jumping out of the signal, a thread that has handled wasm traps still turns Go's own faults into panics. `TestGoFaultsAfterTrapsOnSameThread` checks that.

## Faults that aren't wasm's

- **A fault in Go code goes to Go's handler**, which makes it a panic as usual: a nil dereference, or a division by zero on amd64. A fault in a host function, with wasm frames on the native stack under it, is the host function's: its panic, which traps the guest with `TrapHostPanic` (`TestFaultInHostFunction`).
- **A fault in the blob's own code**, not in wasm, is a bug. It goes to Go's handler, which finds the goroutine in a system call (syscall mode, [runtime.md](runtime.md)), can't turn it into a panic there, and ends the process with a fatal error.
- **A fault in wasm code that isn't a trap ends the process.** If wasm code faults at an address outside every memory of its store, compiled code accessed memory it can't have been allowed to, and may have written some before this access was caught. wasmtime panics, and the blob ends the process: `wasmtime: wasm accessed memory it shouldn't have: ...`. The same happens if the faulting pc is in wasm code but at no trap site.
- **Any other blob panic ends the process** too ([runtime.md](runtime.md#threads-and-stores) says why).

## Windows

Windows has exceptions rather than signals. The blob's `wg_exception` is a vectored exception handler, added at the front of the list. It claims access violations, in-page errors and illegal instructions, and on amd64 integer division by zero and overflow, raised in wasm code. It redirects the thread as on the other OSes, and returns every other exception to Windows, which passes it on to the next handler, Go's.

- **The continue handler.** Windows calls the vectored continue handlers even after an exception handler has resumed the thread, and Go's last continue handler ends the process for any exception that isn't Go's. So the blob adds a continue handler of its own at the front, `wg_exception_continue`, which ends the search when the thread is about to resume at the trap stub.
- **The TEB's stack bounds.** Windows resumes a thread from an exception only if its stack pointer is within the thread's stack as its TEB gives it (`NT_TIB.StackBase` and `StackLimit`), and otherwise ends the process. The native stack isn't the thread's stack. So the handler points the TEB's bounds at the native stack, as Windows' own fibers do, and `trap_stub` puts the thread's bounds back as its first action; it receives them as two extra arguments. The blob reads the TEB from x18 on arm64 (the only place it uses x18) and from `gs:0x30` on amd64.
- **Why not resume as Go does.** Go resumes its own exceptions on the thread's stack, at a stub that then moves to the goroutine's. Under x64 emulation on Windows on ARM, each such resume commits another page of thread stack, until enough traps overflow it.
- **No writes below the stack pointer.** The exception dispatcher's records, the `CONTEXT` being rewritten among them, are on the faulting stack just below the stack pointer, and the dispatcher runs on them until the thread resumes. That's why the redirection changes registers only.
- **Calling convention.** On amd64, Windows calls the handlers with its own calling convention, so they are `extern "win64"` in the System V blob.

## Guard regions

- **Linear memories.** Each memory reserves 4 GiB of address space and makes accessible only its current size; with signals-based traps, a 32 MiB guard region follows the reservation (wasmtime's default). A 32-bit access computes an address from a 32-bit index plus a static offset, so it lands either in the memory or in inaccessible memory. GC heaps are laid out the same way.
- **Native stacks.** Each native stack has an inaccessible guard page between its header and the stack ([runtime.md](runtime.md#native-stacks)). wasm code never gets near it: the stack limit stops it first. The blob's own code reaching it would be a bug, and ends the process.

## Stack overflow

wasm code's stack is limited by wasmtime's stack limit, 512 KiB (wasmtime's default `max_wasm_stack`). When a call enters wasm, wasmtime sets the limit 512 KiB below the current stack pointer, unless a call it is nested in on the same native stack already set one, which then applies to both. Every compiled function checks the stack pointer against the limit in its prologue and traps with `TrapStackOverflow` when it's past it. The native stack is 8 MiB, so the limit always comes first, and the store stays usable after the trap.

Deep nesting of host and wasm calls is limited separately: 16 calls deep (`ErrTooDeep`, [runtime.md](runtime.md#threads-and-stores)).

## Signals during wasm

Signals Go uses for itself keep working while a thread runs wasm. SIGPROF (CPU profiling) and SIGURG (preemption requests) are handled by Go's handlers as for any thread in a system call; on linux/arm64 that depends on x28 holding the goroutine ([platforms.md](platforms.md#x28-on-arm64)). `TestTrapsWhileProfiling` and `TestWinchTrapsWhileProfiling` run traps, Go faults and long wasm loops on every P under the CPU profiler; `TestConcurrentTrapsAndGoFaults` runs traps and Go faults on many goroutines at once.

## Without signal handlers: `WATIGO_SIGNAL_TRAPS=0`

Running a process with `WATIGO_SIGNAL_TRAPS=0` leaves the platform's fault handling alone: the blob installs no handlers (`rt.SignalTraps` is false). Engines then compile code that checks every bounds explicitly and raises traps through calls into the runtime rather than trap instructions, with no guard region after the memories. Memories keep their 4 GiB reservations and still never move.

- The code is slower, about twice as large, and takes about twice as long to compile (figures above).
- Winch needs signals-based traps: `NewEngine(WithCompiler(Winch))` fails in this mode.
- The mode is part of the artifact version: artifacts compiled in one mode don't load in the other ([compilation.md](compilation.md)).
- The test suite's precompiled test artifacts are signals-mode artifacts, so most of the suite can't run in this mode ([platforms.md](platforms.md#what-is-tested-where)).
