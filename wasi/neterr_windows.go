package wasi

import "syscall"

// Winsock's error codes (winerror.h).
const (
	_WSAEINVAL          = syscall.Errno(10022)
	_WSAEMFILE          = syscall.Errno(10024)
	_WSAEDESTADDRREQ    = syscall.Errno(10039)
	_WSAEMSGSIZE        = syscall.Errno(10040)
	_WSAEPROTOTYPE      = syscall.Errno(10041)
	_WSAENOPROTOOPT     = syscall.Errno(10042)
	_WSAEPROTONOSUPPORT = syscall.Errno(10043)
	_WSAESOCKTNOSUPPORT = syscall.Errno(10044)
	_WSAEOPNOTSUPP      = syscall.Errno(10045)
	_WSAEPFNOSUPPORT    = syscall.Errno(10046)
	_WSAEAFNOSUPPORT    = syscall.Errno(10047)
	_WSAEADDRINUSE      = syscall.Errno(10048)
	_WSAEADDRNOTAVAIL   = syscall.Errno(10049)
	_WSAENETDOWN        = syscall.Errno(10050)
	_WSAENETUNREACH     = syscall.Errno(10051)
	_WSAECONNABORTED    = syscall.Errno(10053)
	_WSAECONNRESET      = syscall.Errno(10054)
	_WSAENOBUFS         = syscall.Errno(10055)
	_WSAEISCONN         = syscall.Errno(10056)
	_WSAENOTCONN        = syscall.Errno(10057)
	_WSAESHUTDOWN       = syscall.Errno(10058)
	_WSAETIMEDOUT       = syscall.Errno(10060)
	_WSAECONNREFUSED    = syscall.Errno(10061)
	_WSAEHOSTDOWN       = syscall.Errno(10064)
	_WSAEHOSTUNREACH    = syscall.Errno(10065)
)

// Connection errors, by kind, as this OS reports them.
var (
	errsRefused    = []syscall.Errno{_WSAECONNREFUSED}
	errsTerminated = []syscall.Errno{_WSAECONNRESET, _WSAECONNABORTED, syscall.ERROR_BROKEN_PIPE}
	errsTimedOut   = []syscall.Errno{_WSAETIMEDOUT}
	errsUnroutable = []syscall.Errno{_WSAEHOSTUNREACH, _WSAENETUNREACH}
)

// Socket errors, by the wasi:sockets error-code they are, as wasmtime
// classifies them.
var (
	errsAccess       = []syscall.Errno{syscall.WSAEACCES}
	errsAddrInUse    = []syscall.Errno{_WSAEADDRINUSE}
	errsAddrNotAvail = []syscall.Errno{_WSAEADDRNOTAVAIL}
	errsReset        = []syscall.Errno{_WSAECONNRESET}
	errsAborted      = []syscall.Errno{_WSAECONNABORTED}
	errsDown         = []syscall.Errno{_WSAEHOSTDOWN, _WSAENETDOWN}
	errsMsgSize      = []syscall.Errno{_WSAEMSGSIZE}
	errsNoMemory     = []syscall.Errno{_WSAENOBUFS}
	errsNoSockets    = []syscall.Errno{_WSAEMFILE}
	errsInvalid      = []syscall.Errno{_WSAEINVAL}
	errsNotConnected = []syscall.Errno{_WSAEISCONN, _WSAENOTCONN, _WSAEDESTADDRREQ}
	errsNotSupported = []syscall.Errno{
		_WSAEOPNOTSUPP, _WSAENOPROTOOPT, _WSAEPFNOSUPPORT, _WSAEPROTONOSUPPORT,
		_WSAEPROTOTYPE, _WSAESOCKTNOSUPPORT, _WSAEAFNOSUPPORT,
	}
	// errsBroken are a write to a connection whose sending side is shut
	// down: the output stream is closed.
	errsBroken = []syscall.Errno{_WSAESHUTDOWN, _WSAECONNABORTED, syscall.ERROR_BROKEN_PIPE}
	// errsNoPorts are binding with no ephemeral ports left: Windows says
	// WSAENOBUFS.
	errsNoPorts = []syscall.Errno{_WSAENOBUFS}
)
