//go:build (arm64 || amd64) && (darwin || linux || windows)

package rt

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"
)

var (
	// ErrClosed is returned by any use of a closed object.
	ErrClosed = errors.New("watigo: closed")
	// ErrStoreBusy is returned by closing a store inside a call into it, as
	// from a host function.
	ErrStoreBusy = errors.New("watigo: store is in a call")
	// ErrTooDeep is returned by a call into wasm made with MaxDepth calls
	// already in progress on the store's thread.
	ErrTooDeep = errors.New("watigo: host and wasm calls nested too deeply")
	// ErrNoCompiler is returned for compiling in a build without the
	// compiler.
	ErrNoCompiler = errors.New("watigo: built without the compiler (-tags watigo_nocompiler)")
)

// Unwrapping watigo's public types, for component. Set by watigo at init.
var (
	StoreOf  func(s any) *Store  // a *watigo.Store's state
	EngineOf func(e any) uintptr // a *watigo.Engine's wasmtime Engine; 0 if closed
	// CompileWorkersOf is a *watigo.Engine's compile parallelism
	// (Thread.SetCompileWorkers).
	CompileWorkersOf func(e any) int
	ModuleOf         func(m any) uintptr // a *watigo.Module's wasmtime Module; 0 if closed

	// Compiled loads, with load, the artifact of a component through a
	// *watigo.Engine's cache, made with precompile if the cache has no
	// usable one. It reports false, doing nothing, if the engine has no
	// cache.
	Compiled func(e any, kind string, wasm []byte, precompile func() ([]byte, error), load func([]byte) error) (bool, error)
)

// Store is a store's state. watigo.Store holds one; component reaches it
// with StoreOf.
type Store struct {
	Ptr     uintptr // the wasmtime Store; 0 once closed
	ID      uint64
	Thread  *Thread // its native stack: every call into the store runs on it
	Pending error   // the error a host function ended the call with

	// Public is the *watigo.Store.
	Public any
	// Component is component's state for the store, once it has any.
	Component StoreExt
	// Observer, if set, is told about every host call (hostCall).
	Observer HostCallObserver

	objs  []blobObj // freed by Close
	tapes []*Tape   // freed by Close

	// The contexts of the calls in progress, by depth: ctxs[d] is the
	// context of the call running at depth d+1, which host functions it
	// calls (at depth d+1) are given.
	ctxs [MaxDepth + 1]context.Context

	// Cancellation (Enter, Leave). The blob reads interrupt at every epoch
	// advance and traps if it is set (wg_store_new); it is the blob's, and
	// freed with the store, so a cancellation that runs late checks engine
	// first, under cancelMu, which Close clears before freeing the store.
	// engine is a handle of the store's own, to advance the epoch. watches
	// are the calls whose contexts can end, by depth; the mutex orders a
	// cancellation against the end of its call.
	interrupt *atomic.Uint32
	engine    uintptr
	cancelMu  sync.Mutex
	watches   [MaxDepth + 1]watch
}

// HostCallObserver is told when a call into wasm enters and leaves a host
// function or a Go resource's destructor, with the call's context.
type HostCallObserver interface {
	EnterHost(ctx context.Context)
	ExitHost(ctx context.Context)
}

// watch is a call whose context can end.
type watch struct {
	stop func() bool // ends the context.AfterFunc
	gen  uint64      // the call's, under cancelMu: a cancellation of an earlier call at the depth sees it changed
}

// StoreExt is per-store state of another package, freed with the store.
type StoreExt interface {
	// Free frees its native state, with t, the store's thread. The store
	// is closing: it is already marked closed, but its native state isn't
	// freed yet. Free returns what is left to run once all of it is: the
	// host's Go code, such as resources' Drop methods, or nil.
	Free(t *Thread) (after func())
}

var storeIDs atomic.Uint64

// Limits are a store's limits as wg_store_new takes them (blob/src/lib.rs
// StoreLimits): ^uintptr(0) is no limit.
type Limits struct {
	MemoryBytes, TableElements, Instances, Memories, Tables, Handles uintptr
}

// Init makes s a new store in engine, with limits l.
func (s *Store) Init(engine uintptr, l *Limits) {
	s.ID = storeIDs.Add(1)
	if engine == 0 {
		return // the engine is closed: so is the store
	}
	t := AcquireThread()
	s.engine = t.Call1(Sym.EngineClone, engine)
	out := t.Out()
	s.Ptr = t.Call4(Sym.StoreNew, engine, uintptr(s.ID), out.Addr(), uintptr(unsafe.Pointer(l)))
	s.interrupt = (*atomic.Uint32)(NativePtr(out[0]))
	ReleaseThread(t)
}

// Enter begins a call into wasm under ctx and returns the store's thread;
// if ctx is done already, it returns ctx's error and begins nothing. Leave
// ends every call Enter begins. It panics if the store is closed: callers
// check first.
func (s *Store) Enter(ctx context.Context) (*Thread, error) {
	done := ctx.Done()
	if done != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	t := s.Begin()
	d := t.Depth
	if d >= MaxDepth {
		return nil, ErrTooDeep
	}
	s.ctxs[d] = ctx
	if done != nil {
		s.watch(ctx, d)
	}
	return t, nil
}

// Leave ends the call Enter began on t, whose result is err. An error from
// an interrupted call gets the error of the context that interrupted it
// (Hooks.Interrupted).
func (s *Store) Leave(t *Thread, err error) error {
	d := t.Depth
	ctx := s.ctxs[d]
	s.ctxs[d] = nil
	if s.watches[d].stop != nil {
		s.unwatch(d)
	}
	if err != nil {
		if cause := s.cause(ctx, d); cause != nil {
			err = Hooks.Interrupted(err, cause)
		}
	}
	return err
}

// abandon ends the call that ran at depth d, which a panic left before it
// returned (Thread.abandon), and closes the store once no call is left.
func (s *Store) abandon(d int) {
	s.ctxs[d] = nil
	if s.watches[d].stop != nil {
		s.unwatch(d)
	}
	if d == 0 {
		s.Close()
	}
}

// Context is the context of the call a host function running at depth is
// part of.
func (s *Store) Context(depth int) context.Context {
	if depth > 0 {
		if ctx := s.ctxs[depth-1]; ctx != nil {
			return ctx
		}
	}
	return context.Background()
}

// watch interrupts the call at depth d if ctx ends before it does.
func (s *Store) watch(ctx context.Context, d int) {
	w := &s.watches[d]
	s.cancelMu.Lock()
	w.gen++
	gen := w.gen
	s.cancelMu.Unlock()
	w.stop = context.AfterFunc(ctx, func() { s.cancel(d, gen) })
}

// cancel interrupts the store, if the call it was registered for is still
// in progress: it sets the flag and advances the epoch, so the store traps
// at its next epoch check. It runs on the context's goroutine and never
// uses the store itself.
func (s *Store) cancel(d int, gen uint64) {
	s.cancelMu.Lock()
	defer s.cancelMu.Unlock()
	if s.watches[d].gen != gen || s.engine == 0 {
		return // the call is over
	}
	s.interrupt.Store(1)
	t := AcquireThread()
	t.Call1(Sym.EngineIncrementEpoch, s.engine)
	ReleaseThread(t)
}

// unwatch ends the watch of the call at depth d. The store stays
// interrupted if a call it is nested in has a context that ended.
func (s *Store) unwatch(d int) {
	w := &s.watches[d]
	w.stop()
	w.stop = nil
	s.cancelMu.Lock()
	w.gen++
	var v uint32
	for j := range d {
		if s.watches[j].stop != nil && s.ctxs[j].Err() != nil {
			v = 1
			break
		}
	}
	s.interrupt.Store(v)
	s.cancelMu.Unlock()
}

// cause is the error of the context that ended a call at depth d with
// context ctx: its own, or that of a call it is nested in.
func (s *Store) cause(ctx context.Context, d int) error {
	if ctx != nil && ctx.Done() != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	for j := d - 1; j >= 0; j-- {
		if c := s.ctxs[j]; c != nil && c.Done() != nil {
			if err := c.Err(); err != nil {
				return err
			}
		}
	}
	return nil
}

type blobObj struct{ free, ptr uintptr }

// Own makes s free ptr with free when it closes.
func (s *Store) Own(free, ptr uintptr) { s.objs = append(s.objs, blobObj{free, ptr}) }

// Calls into a store nest: a host function may call back into the store,
// to any depth, as in wasmtime. They all run on the store's native stack,
// each below the one it is nested in, and the blob reaches the store
// through the context lent to the innermost host function (store_cx in
// blob/src/lib.rs). So a call needs nothing from Go but the store's thread,
// at whatever depth it is.

// With runs f on the store's thread. It panics if the store is closed:
// callers check first.
func (s *Store) With(f func(t *Thread)) { f(s.Begin()) }

// Begin returns the store's thread for a call. It panics if the store is
// closed: callers check first.
func (s *Store) Begin() *Thread {
	if t := s.Thread; t != nil && !t.Broken {
		return t
	}
	return s.begin()
}

// begin is Begin for a store's first call (and a closed store, which has no
// thread). A store keeps its native stack for its lifetime, but a Broken
// one is freed once no call is left on it: then the store is closing.
func (s *Store) begin() *Thread {
	if s.Ptr == 0 {
		panic(ErrClosed)
	}
	t := s.Thread
	if t == nil || t.Depth == 0 {
		if t != nil {
			ReleaseThread(t)
		}
		t = AcquireThread()
		s.Thread = t
	}
	t.Store = s
	return t
}

// InCall reports whether a call into the store is in progress: the caller
// is inside it, in a host function.
func (s *Store) InCall() bool { return s.Thread != nil && s.Thread.Depth != 0 }

// Result converts an error from the blob, preferring a pending host error.
func (s *Store) Result(t *Thread, errp uintptr) error {
	err := TakeError(t, errp)
	if err != nil && s.Pending != nil {
		err = s.Pending
	}
	s.Pending = nil
	return err
}

// Close frees the store and everything it owns. Closing a closed store does
// nothing; inside a call into it, Close returns ErrStoreBusy.
//
// The store is closed before anything is freed, so that what runs while
// it closes finds it closed: a Close, or a call, from a resource's Drop
// method, or from a panic's abandon. Drop methods run last, once the
// store's native state is all freed; if one panics, the store is still
// closed and freed.
func (s *Store) Close() error {
	if s.Ptr == 0 {
		return nil
	}
	if s.InCall() {
		return ErrStoreBusy
	}
	t := s.Begin()
	ptr, tapes, ext, objs := s.Ptr, s.tapes, s.Component, s.objs
	s.Ptr, s.tapes, s.Component, s.objs = 0, nil, nil, nil
	for _, tp := range tapes {
		t.Call2(Sym.WordsFree, tp.p, uintptr(tp.n))
		*tp = Tape{}
	}
	var after func()
	if ext != nil {
		after = ext.Free(t)
	}
	for _, o := range objs {
		t.Call1(o.free, o.ptr)
	}
	// No cancellation writes the interrupt flag once engine is 0.
	s.cancelMu.Lock()
	t.Call1(Sym.EngineFree, s.engine)
	s.engine = 0
	s.cancelMu.Unlock()
	t.Call1(Sym.StoreFree, ptr)
	s.Thread, s.interrupt = nil, nil
	ReleaseThread(t)
	if after != nil {
		after()
	}
	return nil
}

// Tape is a buffer of words in native memory, for values native code reads
// or writes across exits: the garbage collector never moves or frees it, and
// it holds no Go pointers. A store frees its tapes when it closes.
type Tape struct {
	p uintptr
	n int
}

// Addr is the tape's address, for native code; 0 if it has none.
func (tp *Tape) Addr() uintptr { return tp.p }

// Tape returns tp's first n words, making it larger (and its contents zero)
// if it has fewer. tp must stay where it is while the store is open.
func (s *Store) Tape(t *Thread, tp *Tape, n int) []uint64 {
	if tp.n < n {
		if tp.p == 0 {
			s.tapes = append(s.tapes, tp)
		} else {
			t.Call2(Sym.WordsFree, tp.p, uintptr(tp.n))
		}
		size := max(n, 16)
		tp.p, tp.n = t.Call1(Sym.WordsNew, uintptr(size)), size
	}
	return unsafe.Slice((*uint64)(NativePtr(tp.p)), n)
}

// gtError mirrors GtError in blob/src/lib.rs.
type gtError struct {
	msg  *byte
	len  uintptr
	trap int32
}

// TakeError converts and frees an error from the blob; p may be 0.
func TakeError(t *Thread, p uintptr) error {
	if p == 0 {
		return nil
	}
	e := (*gtError)(NativePtr(p))
	msg := string(unsafe.Slice(e.msg, e.len))
	code := int(e.trap)
	t.Call1(Sym.ErrorFree, p)
	if code >= 0 {
		return Hooks.Trap(code, msg, nil, nil)
	}
	return errors.New(msg)
}

// NativePtr is the pointer for address p of native memory: memory outside
// the Go heap, such as the blob's allocations, wasm memory, and the tapes,
// arenas and frames the blob writes. The garbage collector never moves or
// frees native memory, so the conversion is valid (and checkptr, in -race
// builds, still checks that p isn't in the Go heap). It is made here, once,
// because vet's unsafeptr check can't tell native memory from Go memory: it
// would flag every conversion of an address the blob returns. Never use it
// for an address of Go memory.
func NativePtr(p uintptr) unsafe.Pointer { return unsafe.Add(nil, p) }

// Artifact kinds (CheckArtifact).
const (
	ArtifactModule    = 1
	ArtifactComponent = 2
)

var errNotArtifact = errors.New("watigo: not an artifact of the kind wanted")

// CheckArtifact checks that b is an artifact of kind by its ELF header, as
// wasmtime reads it: a truncated or foreign one fails. It doesn't check that
// b is one this blob made; a cache keys artifacts by version for that.
func CheckArtifact(b []byte, kind uintptr) error {
	if len(b) == 0 {
		return errNotArtifact
	}
	t := AcquireThread()
	defer ReleaseThread(t)
	got := t.Call2(Sym.ArtifactKind, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)))
	runtime.KeepAlive(b)
	if got != kind {
		return errNotArtifact
	}
	return nil
}

// Bytes copies and frees n bytes at p, which the blob allocated.
func Bytes(t *Thread, free, p, n uintptr) []byte {
	b := append([]byte(nil), unsafe.Slice((*byte)(NativePtr(p)), n)...)
	t.Call2(free, p, n)
	return b
}

// NativeStr is NativeStrs for one string, as a pointer and a length.
func (t *Thread) NativeStr(s string) (uintptr, uintptr) {
	h := (*[2]uintptr)(NativePtr(t.NativeStrs(s)))
	return h[0], h[1]
}

// NativeStrs copies strings into the native stack's header page, which
// native code can hold pointers to while Go code runs during exits (unlike a
// goroutine stack), and returns the address of their (pointer, length)
// headers. They are valid until the next NativeStrs: for lookups by name,
// which run no wasm, so no call nested in them uses the page meanwhile.
// Names too long for the page, which a guest's can be, go in native memory
// of their own, kept until the thread is released.
func (t *Thread) NativeStrs(ss ...string) uintptr {
	size := 16 * len(ss)
	for _, s := range ss {
		size += len(s)
	}
	page := t.names
	if size > len(page) {
		page = t.longNamesPage(size)
	}
	hdr := unsafe.Slice((*[2]uintptr)(unsafe.Pointer(&page[0])), len(ss))
	off := 16 * len(ss)
	for i, s := range ss {
		copy(page[off:], s)
		hdr[i] = [2]uintptr{uintptr(unsafe.Pointer(unsafe.SliceData(page[off:]))), uintptr(len(s))}
		off += len(s)
	}
	return uintptr(unsafe.Pointer(&page[0]))
}

// longNamesPage returns native memory of at least size bytes for
// NativeStrs.
func (t *Thread) longNamesPage(size int) []byte {
	if len(t.longNames) < size {
		t.freeLongNames()
		b, err := mapMem(alignUp(uintptr(size), pageSize))
		if err != nil {
			panic(fmt.Sprintf("watigo: no memory for a name of %d bytes: %v", size, err))
		}
		t.longNames = b
	}
	return t.longNames
}

// freeLongNames frees what longNamesPage mapped.
func (t *Thread) freeLongNames() {
	if t.longNames != nil {
		unmapMem(t.longNames)
		t.longNames = nil
	}
}
