//go:build (arm64 || amd64) && (darwin || linux)

package wasi

import "syscall"

// setHopLimit sets a host socket's unicast hop limit: IP_TTL, or
// IPV6_UNICAST_HOPS on IPv6. c is a connection or listener; without a
// host socket (syscall.Conn) it fails with errors.ErrUnsupported.
func setHopLimit(c any, v6 bool, v int) error {
	return controlSocket(c, func(fd uintptr) error {
		if v6 {
			return syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IPV6, syscall.IPV6_UNICAST_HOPS, v)
		}
		return syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_TTL, v)
	})
}

// clearBroadcast turns a host socket's SO_BROADCAST off.
func clearBroadcast(fd uintptr) error {
	return syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST, 0)
}

// setListenBacklog sets a host listener's backlog by listening again,
// which Linux and BSDs allow.
func setListenBacklog(ln any, n int) error {
	return controlSocket(ln, func(fd uintptr) error { return syscall.Listen(int(fd), n) })
}

// reuseAddrControl is a net.Dialer's Control setting SO_REUSEADDR, so that
// binding to a port isn't refused for a recently closed connection's
// TIME_WAIT, as WASI asks (Go's listeners set it themselves).
func reuseAddrControl(network, address string, c syscall.RawConn) error {
	var err error
	if cerr := c.Control(func(fd uintptr) {
		err = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
	}); cerr != nil {
		return cerr
	}
	return err
}
