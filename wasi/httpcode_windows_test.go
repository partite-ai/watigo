package wasi

import "syscall"

// This OS's errnos for connection failures, for the tests of their
// classification: Winsock's (winerror.h).
const (
	testErrnoRefused     = syscall.Errno(10061) // WSAECONNREFUSED
	testErrnoReset       = syscall.Errno(10054) // WSAECONNRESET
	testErrnoTimedOut    = syscall.Errno(10060) // WSAETIMEDOUT
	testErrnoUnreachable = syscall.Errno(10065) // WSAEHOSTUNREACH
)
