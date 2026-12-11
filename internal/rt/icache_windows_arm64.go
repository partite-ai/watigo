package rt

var (
	procFlushInstructionCache = kernel32.NewProc("FlushInstructionCache")
	procGetCurrentProcess     = kernel32.NewProc("GetCurrentProcess")
)

// flushICache makes code written to [start, end) executable. Windows may not
// let user code maintain the caches, so ask it.
func flushICache(start, end uintptr) {
	proc, _, _ := procGetCurrentProcess.Call()
	procFlushInstructionCache.Call(proc, start, end-start)
}
