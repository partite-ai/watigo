package wasi

import (
	"io/fs"
	"syscall"
	"time"

	types "github.com/partite-ai/watigo/wasi/bindings/wasi/filesystem/types"
)

// linkCount is fi's number of hard links: os.FileInfo on Windows doesn't
// carry it.
func linkCount(fs.FileInfo) (uint64, bool) { return 0, false }

// fileID is fi's file index and volume: os.FileInfo on Windows doesn't carry
// them (os.SameFile loads them lazily).
func fileID(fs.FileInfo) (ino, dev uint64, ok bool) { return 0, 0, false }

// fileTimes is fi's access time; Windows has no status-change time, so it
// is the modification time, as for a filesystem without either.
func fileTimes(fi fs.FileInfo) (atime, ctime time.Time, ok bool) {
	sys, ok := fi.Sys().(*syscall.Win32FileAttributeData)
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	return time.Unix(0, sys.LastAccessTime.Nanoseconds()), fi.ModTime(), true
}

func init() {
	// On Windows, syscall.ENOTDIR is ERROR_PATH_NOT_FOUND, which is also
	// what a missing parent directory gives: os.Root gives it then. That
	// is the likelier case, and a program creating parents expects it as
	// no-entry. A file that isn't a directory, where one is needed, gives
	// no-entry too.
	errnoCodes[syscall.ERROR_PATH_NOT_FOUND] = types.ErrorCodeNoEntry
	errnoCodes[syscall.ERROR_DIR_NOT_EMPTY] = types.ErrorCodeNotEmpty
}
