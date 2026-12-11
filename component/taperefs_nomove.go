//go:build (arm64 || amd64) && (darwin || linux || windows) && !go1.28 && !watigo_pin

package component

import "unsafe"

// tapeRefs holds the Go memory a tape's pointers point to (strings, lists
// and their buffers), while native code may read it: from when a writer
// puts the pointer in until the call that reads it returns.
//
// Go through 1.27 never moves heap objects, so keeping them alive is
// enough: the blob reads them where they are. A release that may move them
// gets taperefs_pin.go instead, which pins them, as cgo's rules ask of Go
// memory that native memory points to. Check each new Go release's runtime
// and GOEXPERIMENTs before moving this line to it; -tags watigo_pin tests
// the pinning version on any release.
type tapeRefs struct {
	keep []unsafe.Pointer
}

// hold returns p as a tape slot, holding what it points to until release.
func (r *tapeRefs) hold(p unsafe.Pointer) uint64 {
	if p == nil {
		return 0
	}
	r.keep = append(r.keep, p)
	return uint64(uintptr(p))
}

func (r *tapeRefs) release() {
	if len(r.keep) > 0 {
		clear(r.keep)
		r.keep = r.keep[:0]
	}
}
