//go:build (arm64 || amd64) && linux

package rt

import (
	"syscall"
	"unsafe"
)

// signalOS tells the blob how to read signal contexts (blob/src/signals.rs).
const signalOS = 1

// sigaction is the kernel's struct sigaction (rt_sigaction). Go installs
// its handlers with SA_RESTORER and its own restorer, which ours keep.
type sigaction struct {
	handler  uintptr
	flags    uint64
	restorer uintptr
	mask     uint64
}

func getSigaction(sig syscall.Signal, act *sigaction) error { return rtSigaction(sig, nil, act) }

func setSigaction(sig syscall.Signal, act *sigaction) error { return rtSigaction(sig, act, nil) }

func rtSigaction(sig syscall.Signal, act, old *sigaction) error {
	_, _, e := syscall.RawSyscall6(syscall.SYS_RT_SIGACTION, uintptr(sig),
		uintptr(unsafe.Pointer(act)), uintptr(unsafe.Pointer(old)), unsafe.Sizeof(act.mask), 0, 0)
	if e != 0 {
		return e
	}
	return nil
}
