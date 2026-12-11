//go:build (arm64 || amd64) && darwin

package rt

import (
	"syscall"
	"unsafe"
)

// signalOS tells the blob how to read signal contexts (blob/src/signals.rs).
const signalOS = 2

// sigaction is libc's struct sigaction. Go installs its handlers with
// libc's sigaction too, as must we: libc supplies the trampoline the
// kernel returns from a handler through.
type sigaction struct {
	handler uintptr
	mask    uint32
	flags   int32
}

// libc's sigaction, called the way package syscall calls libc, as
// golang.org/x/sys/unix does: through a trampoline (signals_darwin.s) to the
// dynamically imported function, with syscall.rawSyscall.

//go:cgo_import_dynamic libc_sigaction sigaction "/usr/lib/libSystem.B.dylib"

var sigactionTrampoline uintptr // signals_darwin.s

//go:linkname rawSyscall syscall.rawSyscall
func rawSyscall(fn, a1, a2, a3 uintptr) (r1, r2 uintptr, err syscall.Errno)

func getSigaction(sig syscall.Signal, act *sigaction) error { return libcSigaction(sig, nil, act) }

func setSigaction(sig syscall.Signal, act *sigaction) error { return libcSigaction(sig, act, nil) }

func libcSigaction(sig syscall.Signal, act, old *sigaction) error {
	_, _, e := rawSyscall(sigactionTrampoline, uintptr(sig), uintptr(unsafe.Pointer(act)), uintptr(unsafe.Pointer(old)))
	if e != 0 {
		return e
	}
	return nil
}
