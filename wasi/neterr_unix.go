//go:build darwin || linux

package wasi

import "syscall"

// Connection errors, by kind, as this OS reports them.
var (
	errsRefused    = []syscall.Errno{syscall.ECONNREFUSED}
	errsTerminated = []syscall.Errno{syscall.ECONNRESET, syscall.EPIPE}
	errsTimedOut   = []syscall.Errno{syscall.ETIMEDOUT}
	errsUnroutable = []syscall.Errno{syscall.EHOSTUNREACH, syscall.ENETUNREACH}
)

// Socket errors, by the wasi:sockets error-code they are, as wasmtime
// classifies them.
var (
	errsAccess       = []syscall.Errno{syscall.EACCES, syscall.EPERM}
	errsAddrInUse    = []syscall.Errno{syscall.EADDRINUSE}
	errsAddrNotAvail = []syscall.Errno{syscall.EADDRNOTAVAIL}
	errsReset        = []syscall.Errno{syscall.ECONNRESET}
	errsAborted      = []syscall.Errno{syscall.ECONNABORTED}
	errsDown         = []syscall.Errno{syscall.EHOSTDOWN, syscall.ENETDOWN}
	errsMsgSize      = []syscall.Errno{syscall.EMSGSIZE}
	errsNoMemory     = []syscall.Errno{syscall.ENOMEM, syscall.ENOBUFS}
	errsNoSockets    = []syscall.Errno{syscall.EMFILE, syscall.ENFILE}
	errsInvalid      = []syscall.Errno{syscall.EINVAL}
	errsNotConnected = []syscall.Errno{syscall.EISCONN, syscall.ENOTCONN, syscall.EDESTADDRREQ}
	errsNotSupported = []syscall.Errno{
		syscall.EOPNOTSUPP, syscall.ENOPROTOOPT, syscall.EPFNOSUPPORT, syscall.EPROTONOSUPPORT,
		syscall.EPROTOTYPE, syscall.ESOCKTNOSUPPORT, syscall.EAFNOSUPPORT,
	}
	// errsBroken are a write to a connection whose sending side is shut
	// down: the output stream is closed.
	errsBroken = []syscall.Errno{syscall.EPIPE}
	// errsNoPorts are binding with no ephemeral ports left, which isn't
	// EADDRINUSE on every OS.
	errsNoPorts []syscall.Errno
)
