//go:build darwin || linux

package wasi

import "syscall"

// This OS's errnos for connection failures, for the tests of their
// classification.
const (
	testErrnoRefused     = syscall.ECONNREFUSED
	testErrnoReset       = syscall.ECONNRESET
	testErrnoTimedOut    = syscall.ETIMEDOUT
	testErrnoUnreachable = syscall.EHOSTUNREACH
)
