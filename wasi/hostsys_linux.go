//go:build arm64 || amd64

package wasi

import (
	"os"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"
)

// What package syscall doesn't wrap on Linux.
const (
	_AT_SYMLINK_NOFOLLOW = 0x100
	_UTIME_OMIT          = 1<<30 - 2
)

// isTerminalFD is whether fd is a terminal: whether it has a termios.
func isTerminalFD(fd uintptr) bool {
	var t syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TCGETS, uintptr(unsafe.Pointer(&t)))
	return errno == 0
}

// lchtimesInRoot sets the times of name, a symlink in root, and not of
// what it links to: utimensat with AT_SYMLINK_NOFOLLOW, in its directory.
// A zero time leaves its time unchanged.
func lchtimesInRoot(root *os.Root, name string, atime, mtime time.Time) error {
	dir, err := root.Open(filepath.Dir(name))
	if err != nil {
		return err
	}
	defer dir.Close()
	base, err := syscall.BytePtrFromString(filepath.Base(name))
	if err != nil {
		return err
	}
	ts := [2]syscall.Timespec{utimeOf(atime), utimeOf(mtime)}
	rc, err := dir.SyscallConn()
	if err != nil {
		return err
	}
	var errno syscall.Errno
	if err := rc.Control(func(fd uintptr) {
		for {
			_, _, errno = syscall.Syscall6(syscall.SYS_UTIMENSAT, fd, uintptr(unsafe.Pointer(base)),
				uintptr(unsafe.Pointer(&ts)), _AT_SYMLINK_NOFOLLOW, 0, 0)
			if errno != syscall.EINTR {
				return
			}
		}
	}); err != nil {
		return err
	}
	if errno != 0 {
		return errno
	}
	return nil
}

// utimeOf is t for utimensat: UTIME_OMIT if it's zero.
func utimeOf(t time.Time) syscall.Timespec {
	if t.IsZero() {
		return syscall.Timespec{Nsec: _UTIME_OMIT}
	}
	return syscall.NsecToTimespec(t.UnixNano())
}
