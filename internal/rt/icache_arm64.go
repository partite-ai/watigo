//go:build arm64 && (darwin || linux)

package rt

// flushICache makes code written to [start, end) executable: on darwin and
// linux, user code may maintain the caches itself.
func flushICache(start, end uintptr) { cacheSync(start, end) }
