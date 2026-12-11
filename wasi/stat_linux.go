package wasi

import (
	"io/fs"
	"syscall"
	"time"
)

// fileTimes is fi's access and status-change times, if the filesystem
// has them.
func fileTimes(fi fs.FileInfo) (atime, ctime time.Time, ok bool) {
	sys, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	return time.Unix(sys.Atim.Unix()), time.Unix(sys.Ctim.Unix()), true
}
