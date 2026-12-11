//go:build (arm64 || amd64) && (darwin || linux || windows)

package watigo

import (
	"runtime"
	"unsafe"

	"github.com/partite-ai/watigo/internal/rt"
)

// Ref is Go's handle to a value of one of wasm's reference types: an
// anyref, externref, exnref or funcref, or a value of one of their
// subtypes, such as a GC struct, array or i31ref. Go never holds the value
// itself: the store keeps it in a table, which roots it so wasm's garbage
// collector keeps it alive, and a Ref is its handle there. A Ref belongs
// to its store.
//
// Refs pass to and from Func.Call and HostFunc as their uint64 values;
// the zero Ref is null. A Ref passed to wasm must match the parameter's
// type, or the call fails.
//
// A Ref made inside a host function is released when the host function
// returns, unless kept with Store.Keep. That covers Refs passed to it,
// returned by calls it makes, and made with NewExternRef. Other Refs
// are held until Store.Release, or until the store closes. Using a
// released Ref is an error.
type Ref uint64

// NewExternRef makes an externref holding v, for wasm to hold and pass
// back. ExternValue returns v.
func (s *Store) NewExternRef(v any) (Ref, error) {
	if s.rt.Ptr == 0 {
		return 0, ErrClosed
	}
	if len(s.externs) >= s.sweepAt {
		s.sweepExterns()
	}
	s.externID++
	id := s.externID
	var h uintptr
	var err error
	s.rt.With(func(t *rt.Thread) {
		out := t.Out()
		h = t.Call3(rt.Sym.ExternRefNew, s.rt.Ptr, uintptr(id), out.Addr())
		if h == 0 {
			err = rt.TakeError(t, out[0])
		}
	})
	if err != nil {
		return 0, err
	}
	if s.externs == nil {
		s.externs = map[uint64]any{}
	}
	s.externs[id] = v
	return Ref(h), nil
}

// sweepExterns forgets the Go values of externrefs wasm has collected.
func (s *Store) sweepExterns() {
	if s.deadBuf == nil {
		s.deadBuf = make([]uint64, 256)
	}
	buf := s.deadBuf
	s.rt.With(func(t *rt.Thread) {
		for {
			n := int(t.Call3(rt.Sym.RefsDead, s.rt.Ptr, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf))))
			for _, id := range buf[:n] {
				delete(s.externs, id)
			}
			if n < len(buf) {
				break
			}
		}
	})
	runtime.KeepAlive(buf)
	s.sweepAt = max(64, 2*len(s.externs))
}

// ExternValue is the Go value of an externref made by NewExternRef.
func (s *Store) ExternValue(r Ref) (any, error) {
	if s.rt.Ptr == 0 {
		return nil, ErrClosed
	}
	var id uintptr
	var err error
	s.rt.With(func(t *rt.Thread) {
		out := t.Out()
		err = rt.TakeError(t, t.Call3(rt.Sym.ExternRefValue, s.rt.Ptr, uintptr(r), out.Addr()))
		id = out[0]
	})
	if err != nil {
		return nil, err
	}
	return s.externs[uint64(id)], nil
}

// Keep keeps a Ref made inside a host function past its return, until
// Release or Close. Outside host functions it does nothing.
func (s *Store) Keep(r Ref) error { return s.refOp(rt.Sym.RefKeep, r) }

// Release releases a Ref. Releasing null does nothing.
func (s *Store) Release(r Ref) error { return s.refOp(rt.Sym.RefRelease, r) }

func (s *Store) refOp(fn uintptr, r Ref) error {
	if s.rt.Ptr == 0 {
		return ErrClosed
	}
	var err error
	s.rt.With(func(t *rt.Thread) { err = rt.TakeError(t, t.Call2(fn, s.rt.Ptr, uintptr(r))) })
	return err
}
