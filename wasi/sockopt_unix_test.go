//go:build darwin || linux

package wasi

import "syscall"

// broadcastOn is whether a host socket's SO_BROADCAST is on.
func broadcastOn(fd uintptr) (bool, error) {
	v, err := syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST)
	return v != 0, err
}
