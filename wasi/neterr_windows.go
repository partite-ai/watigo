package wasi

import "syscall"

// Connection errors, by kind, as this OS reports them: Winsock's codes
// (winerror.h).
const (
	_WSAECONNABORTED = syscall.Errno(10053)
	_WSAECONNRESET   = syscall.Errno(10054)
	_WSAENETUNREACH  = syscall.Errno(10051)
	_WSAETIMEDOUT    = syscall.Errno(10060)
	_WSAECONNREFUSED = syscall.Errno(10061)
	_WSAEHOSTUNREACH = syscall.Errno(10065)
)

var (
	errsRefused    = []syscall.Errno{_WSAECONNREFUSED}
	errsTerminated = []syscall.Errno{_WSAECONNRESET, _WSAECONNABORTED, syscall.ERROR_BROKEN_PIPE}
	errsTimedOut   = []syscall.Errno{_WSAETIMEDOUT}
	errsUnroutable = []syscall.Errno{_WSAEHOSTUNREACH, _WSAENETUNREACH}
)
