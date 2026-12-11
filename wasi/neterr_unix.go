//go:build darwin || linux

package wasi

import "syscall"

// Connection errors, by kind, as this OS reports them.
var (
	errsRefused    = []syscall.Errno{syscall.ECONNREFUSED}
	errsTerminated = []syscall.Errno{syscall.ECONNRESET, syscall.EPIPE}
	errsTimedOut   = []syscall.Errno{syscall.ETIMEDOUT}
	errsUnroutable = []syscall.Errno{syscall.EHOSTUNREACH, syscall.ENETUNREACH}
)
