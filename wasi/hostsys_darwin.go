//go:build arm64 || amd64

package wasi

import (
	"os"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"
)

// _SYS_OPENAT is openat's system call number, which package syscall
// doesn't have on macOS (it has been 463 since macOS 10.10).
const _SYS_OPENAT = 463

// isTerminalFD is whether fd is a terminal: whether it has a termios.
func isTerminalFD(fd uintptr) bool {
	var t syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TIOCGETA, uintptr(unsafe.Pointer(&t)))
	return errno == 0
}

// lchtimesInRoot sets the times of name, a symlink in root, and not of
// what it links to. macOS has no lutimes at a directory that package
// syscall reaches, so the symlink itself is opened (O_SYMLINK) in its
// directory, and its times set with futimes, to the microsecond. (os.Root
// doesn't pass O_SYMLINK through: it follows the link.) A zero time
// leaves its time unchanged; the time kept is kept to the microsecond.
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
	rc, err := dir.SyscallConn()
	if err != nil {
		return err
	}
	var ferr error
	if err := rc.Control(func(dirfd uintptr) {
		var fd uintptr
		var errno syscall.Errno
		for {
			fd, _, errno = syscall.Syscall6(_SYS_OPENAT, dirfd, uintptr(unsafe.Pointer(base)),
				syscall.O_RDONLY|syscall.O_SYMLINK|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0, 0, 0)
			if errno != syscall.EINTR {
				break
			}
		}
		if errno != 0 {
			ferr = errno
			return
		}
		defer syscall.Close(int(fd))
		ferr = futimesKeeping(int(fd), atime, mtime)
	}); err != nil {
		return err
	}
	return ferr
}

// futimesKeeping sets fd's times, keeping the one a zero time leaves
// unchanged.
func futimesKeeping(fd int, atime, mtime time.Time) error {
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return err
	}
	tv := []syscall.Timeval{
		syscall.NsecToTimeval(syscall.TimespecToNsec(st.Atimespec)),
		syscall.NsecToTimeval(syscall.TimespecToNsec(st.Mtimespec)),
	}
	if !atime.IsZero() {
		tv[0] = syscall.NsecToTimeval(atime.UnixNano())
	}
	if !mtime.IsZero() {
		tv[1] = syscall.NsecToTimeval(mtime.UnixNano())
	}
	return syscall.Futimes(fd, tv)
}
