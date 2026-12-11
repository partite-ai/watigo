//go:build (arm64 || amd64) && darwin

package rt

// dropPages reports false: darwin's madvise doesn't promise zero pages, so
// resetMem clears them.
func dropPages(b []byte) bool { return false }
