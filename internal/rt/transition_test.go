//go:build (arm64 || amd64) && (darwin || linux || windows)

package rt

import "testing"

// Go -> native -> Go with nothing in between: the cost every call into the
// blob pays on top of its own work.
func BenchmarkTransition(b *testing.B) {
	if err := Load(); err != nil {
		b.Fatal(err)
	}
	noop := allSymbols["wg_noop"]
	if noop == 0 {
		b.Skip("image has no wg_noop")
	}
	th := AcquireThread()
	defer ReleaseThread(th)
	for b.Loop() {
		th.Call0(noop)
	}
}
