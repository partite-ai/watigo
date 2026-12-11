//go:build arm64 || amd64

package wasi

import (
	"os"
	"syscall"
	"time"
)

// isTerminalFD is whether fd is a console.
func isTerminalFD(fd uintptr) bool {
	var mode uint32
	return syscall.GetConsoleMode(syscall.Handle(fd), &mode) == nil
}

var procReOpenFile = syscall.NewLazyDLL("kernel32.dll").NewProc("ReOpenFile")

// lchtimesInRoot sets the times of name, a symlink in root, and not of
// what it links to: the link itself is opened (its reparse point), then
// reopened to write its attributes, which os.Root can't open it for. A
// zero time leaves its time unchanged.
func lchtimesInRoot(root *os.Root, name string, atime, mtime time.Time) error {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var ferr error
	if err := rc.Control(func(fd uintptr) {
		r, _, e := procReOpenFile.Call(fd, syscall.FILE_WRITE_ATTRIBUTES,
			syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
			syscall.FILE_FLAG_OPEN_REPARSE_POINT|syscall.FILE_FLAG_BACKUP_SEMANTICS)
		h := syscall.Handle(r)
		if h == syscall.InvalidHandle {
			ferr = e
			return
		}
		defer syscall.CloseHandle(h)
		// A zero FILETIME leaves a time unchanged.
		var a, m syscall.Filetime
		if !atime.IsZero() {
			a = syscall.NsecToFiletime(atime.UnixNano())
		}
		if !mtime.IsZero() {
			m = syscall.NsecToFiletime(mtime.UnixNano())
		}
		ferr = syscall.SetFileTime(h, nil, &a, &m)
	}); err != nil {
		return err
	}
	return ferr
}
