//go:build arm64 || amd64

package wasi

import "syscall"

// setHopLimit sets a host socket's unicast hop limit: IP_TTL, or
// IPV6_UNICAST_HOPS on IPv6. c is a connection or listener; without a
// host socket (syscall.Conn) it fails with errors.ErrUnsupported.
func setHopLimit(c any, v6 bool, v int) error {
	return controlSocket(c, func(fd uintptr) error {
		if v6 {
			return syscall.SetsockoptInt(syscall.Handle(fd), syscall.IPPROTO_IPV6, syscall.IPV6_UNICAST_HOPS, v)
		}
		return syscall.SetsockoptInt(syscall.Handle(fd), syscall.IPPROTO_IP, syscall.IP_TTL, v)
	})
}

// clearBroadcast turns a host socket's SO_BROADCAST off.
func clearBroadcast(fd uintptr) error {
	return syscall.SetsockoptInt(syscall.Handle(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST, 0)
}

// setListenBacklog sets a host listener's backlog by listening again.
// Windows accepts that but keeps the backlog it had.
func setListenBacklog(ln any, n int) error {
	return controlSocket(ln, func(fd uintptr) error { return syscall.Listen(syscall.Handle(fd), n) })
}

// reuseAddrControl is nil: on Windows, binding isn't refused for a
// closed connection's TIME_WAIT, and SO_REUSEADDR means something else.
var reuseAddrControl func(network, address string, c syscall.RawConn) error
