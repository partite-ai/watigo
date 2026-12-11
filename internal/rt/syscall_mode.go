//go:build (arm64 || amd64) && (darwin || linux || windows)

package rt

import _ "unsafe" // for go:linkname

// These are on the runtime's list of linknamed symbols it keeps stable
// ("do not remove or change the type signature", go.dev/issue/67401).

//go:linkname entersyscall runtime.entersyscall
func entersyscall()

//go:linkname exitsyscall runtime.exitsyscall
func exitsyscall()

// Native code runs in syscall mode, so the goroutine's P can go to other
// goroutines and the GC does not wait for it.
//
// entersyscall records its caller's frame, which the GC scans while the
// goroutine is in the syscall state, and exitsyscall must be called from that
// frame or one below it. Native code is entered from enterNativeSyscall.
// Every exit to Go goes through exitNative, whose frame is always at the same
// place below it (asm: nativeExit): exitNative leaves syscall mode on entry
// and enters it again before going back to native code. From then on the
// recorded frame is exitNative's, which is gone, but intact: nothing writes
// to the goroutine stack while native code runs, and the next exit writes
// the same values there before exitsyscall. So a call that has been resumed
// returns through exitNative too, to leave syscall mode there; one that
// never exited returns straight to enterNativeSyscall, which leaves it.
//
// The runtime reads the recorded frame in the GC's stack scan, tracebacks
// (runtime.Stack, goroutine profiles) and the execution tracer, which unwinds
// by frame pointers. exits_test.go (the watigo package) checks each of them
// on goroutines caught in native code after an exit.
//
// Nothing between entersyscall and exitsyscall may grow the stack.

// enterNativeSyscall calls c.fn on the native stack and returns, out of
// syscall mode, when it returns.
//
//go:nosplit
func enterNativeSyscall(c *callCtx) {
	c.resumed = false
	entersyscall()
	enterNative(c)
	if !c.resumed {
		exitsyscall()
	}
}

// exitNative serves an exit from native code and reports whether to go back
// into it (false: the native function has returned).
//
//go:nosplit
//go:norace
func exitNative(c *callCtx) bool {
	exitsyscall()
	if c.status == 0 {
		return false
	}
	t := c.thread
	if c.kind == exitHostCall { // the hot exit
		c.ret = t.hostCall(c.x0, c.x2, c.x3, int(c.x4))
	} else {
		c.ret = t.handleExit()
	}
	c.resumed = true // after any nested call's
	entersyscall()
	return true
}
