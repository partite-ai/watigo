//go:build (arm64 || amd64) && (darwin || linux || windows) && (go1.28 || watigo_pin)

package component

import (
	"runtime"
	"unsafe"
)

// tapeRefs holds the Go memory a tape's pointers point to (strings, lists
// and their buffers), while native code may read it: from when a writer
// puts the pointer in until the call that reads it returns.
//
// This is the version for Go releases not yet checked to keep heap objects
// where they are (taperefs_nomove.go): it pins them, as cgo's rules ask of
// Go memory that native memory points to. About 20ns an object.
type tapeRefs struct {
	pins runtime.Pinner
	held bool
}

// hold returns p as a tape slot, holding what it points to until release.
func (r *tapeRefs) hold(p unsafe.Pointer) uint64 {
	if p == nil {
		return 0
	}
	r.pins.Pin(p)
	r.held = true
	return uint64(uintptr(p))
}

func (r *tapeRefs) release() {
	if r.held {
		r.pins.Unpin()
		r.held = false
	}
}
