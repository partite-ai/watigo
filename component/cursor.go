//go:build (arm64 || amd64) && (darwin || linux || windows)

package component

import (
	"errors"
	"fmt"
	"math"
	"unsafe"

	"github.com/partite-ai/watigo/component/types"
	"github.com/partite-ai/watigo/internal/rt"
)

// Cursors: the call API generated code uses (docs/component.md). A Writer
// writes values onto a tape in order, a Reader reads them in order;
// neither knows slot offsets. They are pointers bumped per
// slot, unchecked: binding checks a function's type against the generated
// code's once, so each tape has exactly the slots the code writes or reads.
// A cursor is its tape's start and an offset, never a pointer past the
// tape's end: the GC would take that for a pointer to the next object.
//
// Errors (a moved handle, a nil variant) are recorded, and returned by Err;
// Call fails with a writer's error without calling.

// Writer writes values in order: a call's arguments, or a host function's
// results. A small value: keep it in a local, and pass a pointer to it.
type Writer struct {
	base unsafe.Pointer
	off  uintptr
	e    *encState
}

// Reader reads values in order: a call's results, or a host function's
// arguments.
type Reader struct {
	base unsafe.Pointer
	off  uintptr
	d    *decState
}

// Layout is what cursors need to know of a variant, option or result, or of
// a list's element type: how much room they take. Make one at init with
// LayoutOf.
type Layout struct {
	slots int
	cases []int
}

// LayoutOf returns t's layout. Generated code calls it at init, so it
// panics if t is invalid.
func LayoutOf(t types.Type) *Layout {
	ct, err := lowerType(t)
	if err != nil {
		panic(err)
	}
	return layoutOf(ct)
}

func layoutOf(t *ctype) *Layout {
	l := &Layout{slots: t.slots}
	switch t.kind {
	case kVariant:
		for _, m := range t.Members {
			l.cases = append(l.cases, slotsOf(m.Type))
		}
	case kOption:
		l.cases = []int{0, t.Elem.slots}
	case kResult:
		l.cases = []int{slotsOf(t.Ok), slotsOf(t.Err)}
	}
	return l
}

func slotsOf(t *ctype) int {
	if t == nil {
		return 0
	}
	return t.slots
}

// The cursors' encState and decState are set up once, when their Frame or
// HostCall is made (storeOf, hostCallAt), and their errors are reset at the
// start of each call (Func.Begin, hostCall).

// Args returns a writer for the call's arguments.
func (c *Frame) Args() Writer {
	return Writer{base: unsafe.Pointer(unsafe.SliceData(c.params)), e: &c.es}
}

// Results returns a reader for the call's results, valid until the next
// call at the same depth (Begin). Own handles in them that Go hasn't read by
// then are dropped.
func (c *Frame) Results() Reader {
	if inst := c.f.inst; c.ds.inst != inst {
		c.ds.inst = inst
	}
	return Reader{base: unsafe.Pointer(unsafe.SliceData(c.results)), d: &c.ds}
}

// Args returns a reader for the host call's arguments, valid during the
// call. Own handles in them that the host function doesn't read are dropped
// when it returns.
//
// Strings and lists in the arguments stay in the instance's memory until
// they are read, and reading copies them. So read every argument before
// calling into the instance: a call can run guest code that changes those
// bytes, and a read after it, or a second read of the same argument, gets
// what is there then, not what the guest passed. Generated bindings and
// Define read them all before calling the Go function.
func (h *HostCall) Args() Reader {
	return Reader{base: unsafe.Pointer(unsafe.SliceData(h.params)), d: &h.ds}
}

// Results returns a writer for the host call's results.
func (h *HostCall) Results() Writer {
	return Writer{base: unsafe.Pointer(unsafe.SliceData(h.results)), e: &h.es}
}

func (w *Writer) put(v uint64) {
	*(*uint64)(unsafe.Add(w.base, w.off)) = v
	w.off += 8
}

func (w *Writer) Bool(v bool) {
	var x uint64
	if v {
		x = 1
	}
	w.put(x)
}
func (w *Writer) S8(v int8)     { w.put(uint64(int64(v))) }
func (w *Writer) U8(v uint8)    { w.put(uint64(v)) }
func (w *Writer) S16(v int16)   { w.put(uint64(int64(v))) }
func (w *Writer) U16(v uint16)  { w.put(uint64(v)) }
func (w *Writer) S32(v int32)   { w.put(uint64(int64(v))) }
func (w *Writer) U32(v uint32)  { w.put(uint64(v)) }
func (w *Writer) S64(v int64)   { w.put(uint64(v)) }
func (w *Writer) U64(v uint64)  { w.put(v) }
func (w *Writer) F32(v float32) { w.put(uint64(math.Float32bits(v))) }
func (w *Writer) F64(v float64) { w.put(math.Float64bits(v)) }

// Enum writes case v of an enum of n cases. A case past them fails the
// call, before it runs.
func (w *Writer) Enum(v, n uint32) {
	if v >= n {
		w.Fail(fmt.Errorf("component: enum case %d of %d cases", v, n))
	}
	w.put(uint64(v))
}

// Flags writes flags v, of n flags. A flag set past them fails the call,
// before it runs.
func (w *Writer) Flags(v uint64, n int) {
	if n < 64 && v>>n != 0 {
		w.Fail(fmt.Errorf("component: flags %#x set more than %d flags", v, n))
	}
	w.put(v)
}

// Char writes a char; the runtime rejects an invalid one.
func (w *Writer) Char(v rune) { w.put(uint64(uint32(v))) }

func (w *Writer) String(v string) {
	w.put(w.e.ptr(unsafe.Pointer(unsafe.StringData(v))))
	w.put(uint64(len(v)))
}

// Own writes h as an own: h moves to the callee. In an export call's
// arguments, it moves when the call runs: if the call fails before reaching
// the guest, h is still the caller's.
func (w *Writer) Own(h Handle) {
	v, err := w.e.lowerHandle(h.p, true)
	if err != nil {
		w.Fail(err)
	}
	w.put(v)
}

// Borrow writes h as a borrow: it is lent for the call.
func (w *Writer) Borrow(h Handle) {
	v, err := w.e.lowerHandle(h.p, false)
	if err != nil {
		w.Fail(err)
	}
	w.put(v)
}

// Case starts case tag of a variant, option or result: write its payload,
// if any, then call EndCase.
func (w *Writer) Case(l *Layout, tag uint32) { w.put(uint64(tag)) }

// EndCase ends case tag, skipping the slots other cases' payloads need.
func (w *Writer) EndCase(l *Layout, tag uint32) {
	w.off += uintptr(8 * (l.slots - 1 - l.cases[tag]))
}

// List writes a list of n elements of layout l, and returns a writer for
// the elements.
func (w *Writer) List(l *Layout, n int) Writer {
	if n == 0 {
		w.put(0)
		w.put(0)
		return Writer{e: w.e}
	}
	buf := make([]uint64, n*l.slots)
	p := unsafe.Pointer(&buf[0])
	w.put(w.e.ptr(p))
	w.put(uint64(n))
	return Writer{base: p, e: w.e}
}

// Fail records err: the call fails with it. The first error is kept.
func (w *Writer) Fail(err error) {
	if w.e.err == nil {
		w.e.err = err
	}
}

// Err is the first error recorded.
func (w *Writer) Err() error { return w.e.err }

// Number is the element types of lists passed as packed arrays: Go memory,
// not copied.
type Number interface {
	~int8 | ~uint8 | ~int16 | ~uint16 | ~int32 | ~uint32 | ~int64 | ~uint64 | ~float32 | ~float64
}

// PutSlice writes a list of numbers: xs itself, not a copy, so it must not
// change until the call returns.
func PutSlice[T Number](w *Writer, xs []T) {
	if len(xs) == 0 {
		w.put(0)
		w.put(0)
		return
	}
	w.put(w.e.ptr(unsafe.Pointer(unsafe.SliceData(xs))))
	w.put(uint64(len(xs)))
}

func (r *Reader) next() uint64 {
	v := *(*uint64)(unsafe.Add(r.base, r.off))
	r.off += 8
	return v
}

func (r *Reader) Bool() bool   { return r.next() != 0 }
func (r *Reader) S8() int8     { return int8(r.next()) }
func (r *Reader) U8() uint8    { return uint8(r.next()) }
func (r *Reader) S16() int16   { return int16(r.next()) }
func (r *Reader) U16() uint16  { return uint16(r.next()) }
func (r *Reader) S32() int32   { return int32(r.next()) }
func (r *Reader) U32() uint32  { return uint32(r.next()) }
func (r *Reader) S64() int64   { return int64(r.next()) }
func (r *Reader) U64() uint64  { return r.next() }
func (r *Reader) F32() float32 { return math.Float32frombits(uint32(r.next())) }
func (r *Reader) F64() float64 { return math.Float64frombits(r.next()) }
func (r *Reader) Char() rune   { return rune(r.next()) }

// String reads a string. A host function's argument is copied out of the
// instance's memory as it is now (see HostCall.Args).
func (r *Reader) String() string { p := r.next(); return r.d.str(p, r.next()) }

// Own reads an own: the caller owns the handle. An own can be read once: a
// second read of it fails. On failure it returns the zero Handle.
func (r *Reader) Own() Handle {
	p := (*uint64)(unsafe.Add(r.base, r.off))
	h, err := r.d.store.liftHandle(r.next(), true, nil, r.d.inst)
	if err != nil {
		r.Fail(err)
		return Handle{}
	}
	*p = slotTaken
	return Handle{h}
}

// Borrow reads a borrow, valid until the host call returns. On failure it
// returns the zero Handle.
func (r *Reader) Borrow() Handle {
	v := r.next()
	if r.d.hc == nil {
		r.Fail(errors.New("component: a borrow outside a host call"))
		return Handle{}
	}
	h, err := r.d.hc.borrow(v)
	if err != nil {
		r.Fail(err)
		return Handle{}
	}
	return Handle{h}
}

// BorrowImpl reads a borrow and returns its Go implementation, or nil for
// a resource a guest implements. Unlike Borrow it makes no Handle: for a
// host function that needs only the implementation, such as a method's
// self.
func (r *Reader) BorrowImpl() any {
	v := r.next()
	if r.d.hc == nil {
		r.Fail(errors.New("component: a borrow outside a host call"))
		return nil
	}
	impl, err := r.d.store.goImpl(v)
	if err != nil {
		r.Fail(err)
	}
	return impl
}

// Case reads the case of a variant, option or result: read its payload, if
// any, then call EndCase.
func (r *Reader) Case(l *Layout) uint32 { return uint32(r.next()) }

// EndCase ends case tag.
func (r *Reader) EndCase(l *Layout, tag uint32) {
	r.off += uintptr(8 * (l.slots - 1 - l.cases[tag]))
}

// List reads a list of elements of layout l: their number, and a reader
// for them. For a host function's argument, the elements stay in the
// instance's memory, and each is read as it is then (see HostCall.Args).
func (r *Reader) List(l *Layout) (int, Reader) {
	p, n := r.next(), r.next()
	if n == 0 { // p may be any aligned non-null value: not a pointer
		return 0, Reader{d: r.d}
	}
	return int(n), Reader{base: rt.NativePtr(uintptr(p)), d: r.d}
}

func (r *Reader) Fail(err error) {
	if r.d.err == nil {
		r.d.err = err
	}
}

// Err is the first error recorded.
func (r *Reader) Err() error { return r.d.err }

// Slice reads a list of numbers. An export's result shares the frame's copy
// of it; a host call's argument is copied out of the instance's memory as
// it is now (see HostCall.Args).
func Slice[T Number](r *Reader) []T {
	p, n := r.next(), r.next()
	if n == 0 {
		return nil
	}
	if own := r.d.own; own != nil {
		b := own.owned[p]
		return unsafe.Slice((*T)(unsafe.Pointer(unsafe.SliceData(b))), n)
	}
	return copySlice[T](p, n)
}
