//go:build (arm64 || amd64) && linux

package rt

import "syscall"

// dropPages frees b's pages: private anonymous memory reads as zero after.
func dropPages(b []byte) bool { return syscall.Madvise(b, syscall.MADV_DONTNEED) == nil }
