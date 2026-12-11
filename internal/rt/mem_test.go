//go:build (arm64 || amd64) && (darwin || linux || windows)

package rt

import (
	"bytes"
	"testing"
	"unsafe"
)

// The image's own memcpy/memmove/memset (blob/src/mem_aarch64.rs), checked
// against Go's copy for every size up to 300, alignments 0-15 and overlaps
// in both directions.
func TestBlobMem(t *testing.T) {
	if err := Load(); err != nil {
		t.Fatal(err)
	}
	fn := allSymbols["wg_test_mem"]
	if fn == 0 {
		t.Skip("image has no wg_test_mem")
	}
	th := AcquireThread()
	defer ReleaseThread(th)
	// Native memory, so pointers stay valid during the calls.
	buf := th.names[:2048]
	ref := make([]byte, len(buf))
	fill := func() {
		for i := range buf {
			buf[i] = byte(i*7 + i>>8)
		}
		copy(ref, buf)
	}
	at := func(i int) uintptr { return uintptr(unsafe.Pointer(&buf[i])) }
	for n := 0; n <= 300; n++ {
		for so := 0; so < 16; so++ {
			for do := 0; do < 16; do++ {
				// Disjoint memcpy and memmove.
				for op := uintptr(0); op < 2; op++ {
					fill()
					s, d := 64+so, 1024+do
					th.Call4(fn, op, at(d), at(s), uintptr(n))
					copy(ref[d:d+n], ref[s:s+n])
					if !bytes.Equal(buf, ref) {
						t.Fatalf("op %d n %d src %d dst %d", op, n, s, d)
					}
				}
				// Overlapping memmove, both directions.
				for _, delta := range []int{-37, -16, -1, 1, 3, 16, 33} {
					fill()
					s := 512 + so
					d := s + delta + do
					th.Call4(fn, 1, at(d), at(s), uintptr(n))
					copy(ref[d:d+n], ref[s:s+n])
					if !bytes.Equal(buf, ref) {
						t.Fatalf("memmove overlap n %d src %d dst %d", n, s, d)
					}
				}
			}
			// memset
			fill()
			d := 100 + so
			th.Call4(fn, 2, at(d), 0xa5, uintptr(n))
			for i := range n {
				ref[d+i] = 0xa5
			}
			if !bytes.Equal(buf, ref) {
				t.Fatalf("memset n %d dst %d", n, d)
			}
		}
	}
}
