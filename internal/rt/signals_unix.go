//go:build (arm64 || amd64) && (darwin || linux)

package rt

import (
	"fmt"
	"runtime"
	"syscall"
	"unsafe"
)

// Signals-based traps (blob/src/signals.rs): wasm code traps by faulting,
// and the blob's handler, installed in place of Go's for the signals it
// raises, turns a fault in wasm code into a trap and hands every other one
// to Go's handler. That's the arrangement the os/signal documentation asks
// of non-Go code that handles synchronous signals: it keeps Go's handlers
// and their flags (SA_ONSTACK among them) and calls them for faults that
// aren't its own.

// trapSignals are the signals wasm code raises: SIGSEGV and SIGBUS for
// accesses past the end of a memory (macOS raises SIGBUS for guard pages),
// SIGILL for traps, and on x86_64 SIGFPE for division by zero.
func trapSignals() []syscall.Signal {
	s := []syscall.Signal{syscall.SIGSEGV, syscall.SIGBUS, syscall.SIGILL}
	if runtime.GOARCH == "amd64" {
		s = append(s, syscall.SIGFPE)
	}
	return s
}

// installSignalHandlers installs the blob's signal handler and reports
// whether engines may use signals-based traps. It runs once, when the blob
// loads, before any engine exists.
func installSignalHandlers(t *Thread) bool {
	sigs := trapSignals()
	old := make([]sigaction, len(sigs))
	prev := new([32]uintptr) // Go's handlers, by signal number
	for i, s := range sigs {
		if err := getSigaction(s, &old[i]); err != nil {
			return false
		}
		// SIG_DFL or SIG_IGN: Go isn't handling it, so a fault that isn't
		// wasm's would have nowhere to go.
		if old[i].handler <= 1 {
			return false
		}
		prev[s] = old[i].handler
	}
	t.Call2(Sym.SignalsInit, signalOS, uintptr(unsafe.Pointer(prev)))
	for i, s := range sigs {
		act := old[i]
		act.handler = Sym.Signal
		if err := setSigaction(s, &act); err != nil {
			panic(fmt.Sprintf("watigo: installing the %v handler: %v", s, err))
		}
	}
	return true
}
