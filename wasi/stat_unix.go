//go:build darwin || linux

package wasi

import (
	"io/fs"
	"syscall"
)

// linkCount is fi's number of hard links, if the filesystem has them.
func linkCount(fi fs.FileInfo) (uint64, bool) {
	sys, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(sys.Nlink), true
}

// fileID is fi's inode and device, if the filesystem has them.
func fileID(fi fs.FileInfo) (ino, dev uint64, ok bool) {
	sys, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return uint64(sys.Ino), uint64(sys.Dev), true
}
