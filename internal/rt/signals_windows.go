//go:build (arm64 || amd64) && windows

package rt

import (
	"fmt"
	"syscall"
)

// Signals-based traps (blob/src/signals.rs) on Windows: wasm code traps by
// raising exceptions (access violations, illegal instructions, and on x86_64
// integer division by zero and overflow). The blob's vectored exception
// handler, added in front of Go's, turns those raised in wasm code into
// traps and passes every other one on to the next handler, Go's.
//
// Windows calls the vectored continue handlers even after an exception
// handler resumes the thread, and Go's last one ends the process for any
// exception that isn't Go's. So the blob adds a continue handler too, in
// front of Go's, which ends the search for the exceptions the blob handled.

var (
	procAddVectoredExceptionHandler = kernel32.NewProc("AddVectoredExceptionHandler")
	procAddVectoredContinueHandler  = kernel32.NewProc("AddVectoredContinueHandler")
)

// signalOS is the blob's OS_WINDOWS.
const signalOS = 3

// installSignalHandlers adds the blob's vectored handlers, first in line,
// and reports that engines may use signals-based traps. It runs once, when
// the blob loads, before any engine exists.
func installSignalHandlers(t *Thread) bool {
	t.Call2(Sym.SignalsInit, signalOS, 0)
	for _, h := range []struct {
		add     *syscall.LazyProc
		handler uintptr
	}{
		{procAddVectoredContinueHandler, Sym.ExceptionContinue},
		{procAddVectoredExceptionHandler, Sym.Exception},
	} {
		if r, _, err := h.add.Call(1, h.handler); r == 0 {
			panic(fmt.Sprintf("watigo: adding a vectored exception handler: %v", err))
		}
	}
	return true
}
